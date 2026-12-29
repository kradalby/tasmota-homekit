package tasmotahomekit

import (
	"context"
	"errors"
	"hash/fnv"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/brutella/hap"
	"github.com/brutella/hap/accessory"
	"tailscale.com/util/eventbus"

	"github.com/kradalby/tasmota-homekit/events"
	"github.com/kradalby/tasmota-homekit/plugs"
)

func hashString(s string) uint64 {
	h := fnv.New64a()
	h.Write([]byte(s))
	return h.Sum64()
}

// hapWriteTimeout bounds a HomeKit write's command, so a plug that does not
// answer holds back later writes to it only this long.
const hapWriteTimeout = 5 * time.Second

// hapPlugs is the part of plugs.Manager HomeKit uses.
type hapPlugs interface {
	// SetPower switches a plug and returns once the plug has answered.
	SetPower(ctx context.Context, plugID string, on bool) error
	Plug(plugID string) (plugs.Plug, plugs.State, bool)
}

// Switchable is an interface for accessories that can be turned on/off
type Switchable interface {
	SetOn(on bool)
	OnValue() bool
	OnValueRemoteUpdate(f func(on bool))
	ID() uint64
}

// OutletWrapper wraps an accessory.Outlet to implement Switchable
type OutletWrapper struct {
	*accessory.Outlet
}

func (w *OutletWrapper) SetOn(on bool) {
	w.Outlet.Outlet.On.SetValue(on)
}

func (w *OutletWrapper) OnValue() bool {
	return w.Outlet.Outlet.On.Value()
}

func (w *OutletWrapper) OnValueRemoteUpdate(f func(on bool)) {
	w.Outlet.Outlet.On.OnValueRemoteUpdate(f)
}

func (w *OutletWrapper) ID() uint64 {
	return w.Id
}

// LightbulbWrapper wraps an accessory.Lightbulb to implement Switchable
type LightbulbWrapper struct {
	*accessory.Lightbulb
}

func (w *LightbulbWrapper) SetOn(on bool) {
	w.Lightbulb.Lightbulb.On.SetValue(on)
}

func (w *LightbulbWrapper) OnValue() bool {
	return w.Lightbulb.Lightbulb.On.Value()
}

func (w *LightbulbWrapper) OnValueRemoteUpdate(f func(on bool)) {
	w.Lightbulb.Lightbulb.On.OnValueRemoteUpdate(f)
}

func (w *LightbulbWrapper) ID() uint64 {
	return w.Id
}

// HAPManager manages HomeKit accessories and their state synchronization
type HAPManager struct {
	bridge          *accessory.Bridge
	accessories     map[string]Switchable
	accessoryOrder  []string
	manager         hapPlugs
	stateSubscriber *eventbus.Subscriber[events.StateUpdateEvent]
	eventBus        *events.Bus
	eventClient     *eventbus.Client

	// Commands run in the background until Close cancels ctx; mu keeps a
	// new command from starting while Close waits on wg.
	writes map[string]*plugWrites
	ctx    context.Context
	cancel context.CancelFunc
	mu     sync.Mutex
	wg     sync.WaitGroup

	// Runtime info
	server *hap.Server
	store  hap.Store

	// served is closed once the HAP server has stopped.
	served chan struct{}

	// Stats
	incomingCommands atomic.Uint64
	outgoingUpdates  atomic.Uint64
	lastActivity     atomic.Int64 // Unix timestamp
}

// NewHAPManager creates a new HAP manager with accessories for all plugs
func NewHAPManager(
	plugConfigs []plugs.Plug,
	bridgeName string,
	pm hapPlugs,
	bus *events.Bus,
) *HAPManager {
	client, err := bus.Client(events.ClientHAP)
	if err != nil {
		panic(err)
	}

	// Create bridge accessory
	bridge := accessory.NewBridge(accessory.Info{
		Name:         bridgeName,
		Manufacturer: "Tasmota HomeKit",
		Model:        "Bridge",
		SerialNumber: "TB001",
	})

	ctx, cancel := context.WithCancel(context.Background())
	hm := &HAPManager{
		bridge:          bridge,
		accessories:     make(map[string]Switchable),
		accessoryOrder:  make([]string, 0, len(plugConfigs)),
		manager:         pm,
		stateSubscriber: eventbus.Subscribe[events.StateUpdateEvent](client),
		eventBus:        bus,
		eventClient:     client,
		writes:          make(map[string]*plugWrites),
		ctx:             ctx,
		cancel:          cancel,
	}

	// Create accessory for each plug
	for _, plug := range plugConfigs {
		// Skip plugs that are not enabled for HomeKit
		if plug.HomeKit != nil && !*plug.HomeKit {
			slog.Info("Skipping plug for HomeKit", "plug_id", plug.ID, "name", plug.Name)
			continue
		}

		info := accessory.Info{
			Name:         plug.Name,
			Manufacturer: "Tasmota",
			Model:        plug.Model,
			SerialNumber: plug.ID,
		}

		var switchable Switchable
		var acc *accessory.A

		if plug.Type == "bulb" {
			lightbulb := accessory.NewLightbulb(info)
			acc = lightbulb.A
			switchable = &LightbulbWrapper{lightbulb}
			slog.Info("Created HomeKit lightbulb", "plug_id", plug.ID, "name", plug.Name, "id", hashString(plug.ID))
		} else {
			// Default to outlet (plug)
			outlet := accessory.NewOutlet(info)
			acc = outlet.A
			switchable = &OutletWrapper{outlet}
			slog.Info("Created HomeKit outlet", "plug_id", plug.ID, "name", plug.Name, "id", hashString(plug.ID))
		}

		// Set explicit ID to avoid collisions
		acc.Id = hashString(plug.ID)

		// Capture plug ID for closure
		plugID := plug.ID

		// hap calls this after storing the written value, so the request
		// does not wait on the plug, and a resync in send cannot be
		// overwritten by the value it replaces.
		hm.writes[plugID] = &plugWrites{}
		switchable.OnValueRemoteUpdate(func(on bool) {
			slog.Info("HomeKit command received", "plug_id", plugID, "on", on)

			hm.incomingCommands.Add(1)
			hm.lastActivity.Store(time.Now().Unix())
			hm.publishCommand(plugID, on)
			hm.send(plugID, on)
		})

		// Changes stored before stateSubscriber existed were never
		// published to it; later ones will be.
		if _, state, ok := pm.Plug(plug.ID); ok {
			switchable.SetOn(state.On)
		}

		// The accessories are not added to the bridge here: GetAccessories
		// hands the bridge and its children to hap.NewServer, which is what
		// actually publishes them.
		hm.accessories[plug.ID] = switchable
		hm.accessoryOrder = append(hm.accessoryOrder, plug.ID)
	}

	return hm
}

// GetAccessories returns all accessories for the HAP server
func (hm *HAPManager) GetAccessories() []*accessory.A {
	// Collect all accessories
	var accessories []*accessory.A
	accessories = append(accessories, hm.bridge.A) // Add the bridge itself
	for _, plugID := range hm.accessoryOrder {
		acc, ok := hm.accessories[plugID]
		if !ok {
			continue
		}
		switch a := acc.(type) {
		case *OutletWrapper:
			accessories = append(accessories, a.A)
		case *LightbulbWrapper:
			accessories = append(accessories, a.A)
		}
	}

	return accessories
}

// UpdateState updates the HomeKit state for a plug
func (hm *HAPManager) UpdateState(event events.StateUpdateEvent) {
	acc, exists := hm.accessories[event.PlugID]
	if !exists {
		slog.Warn("Accessory not found for plug", "plug_id", event.PlugID)
		return
	}

	// Update HomeKit state
	acc.SetOn(event.On)

	hm.outgoingUpdates.Add(1)
	hm.lastActivity.Store(time.Now().Unix())

	slog.Debug(
		"Updated HomeKit state",
		"plug_id", event.PlugID,
		"on", event.On,
		"accessory_id", acc.ID(),
	)
}

// ProcessStateChanges listens for state changes and updates HomeKit
// Start begins processing state changes.
func (hm *HAPManager) Start(ctx context.Context) {
	go hm.ProcessStateChanges(ctx)
}

// Close cancels the commands still out, waits for them and releases
// subscriptions.
func (hm *HAPManager) Close() {
	hm.mu.Lock()
	hm.cancel()
	hm.mu.Unlock()
	hm.wg.Wait()
	hm.stateSubscriber.Close()
}

// plugWrites orders HomeKit writes to one plug.
type plugWrites struct {
	mu     sync.Mutex    // held while the plug's command is out
	latest atomic.Uint64 // number of the newest write
}

// send switches plugID in the background, so a scene's plugs switch
// together. Each plug takes one command at a time and only the newest write
// is sent, so the last write wins. When that write is done, HomeKit is set to
// the manager's state: the manager publishes only changes, so a write the
// plug did not take would otherwise stay in hap's cache, and hap ignores
// writes equal to its cache.
func (hm *HAPManager) send(plugID string, on bool) {
	w := hm.writes[plugID]
	n := w.latest.Add(1)

	hm.mu.Lock()
	defer hm.mu.Unlock()
	if hm.ctx.Err() != nil {
		return
	}

	hm.wg.Go(func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		if w.latest.Load() != n {
			return
		}

		ctx, cancel := context.WithTimeout(hm.ctx, hapWriteTimeout)
		defer cancel()
		if err := hm.manager.SetPower(ctx, plugID, on); err != nil {
			slog.Error("HomeKit command failed", "plug_id", plugID, "on", on, "error", err)
		}

		if w.latest.Load() != n {
			return
		}
		if _, state, ok := hm.manager.Plug(plugID); ok {
			hm.accessories[plugID].SetOn(state.On)
		}
	})
}

// Serve runs the HAP server's listenAndServe in the background until ctx ends.
func (hm *HAPManager) Serve(ctx context.Context, listenAndServe func(context.Context) error) {
	hm.publishConnectionStatus(events.ConnectionStatusConnecting, "")

	hm.served = make(chan struct{})
	go func() {
		defer close(hm.served)

		hm.publishConnectionStatus(events.ConnectionStatusConnected, "")
		// hap returns ErrServerClosed when ctx ends.
		if err := listenAndServe(ctx); err != nil && !errors.Is(err, http.ErrServerClosed) {
			hm.publishConnectionStatus(events.ConnectionStatusFailed, err.Error())
			slog.Error("HAP server error", "error", err)
			return
		}
		hm.publishConnectionStatus(events.ConnectionStatusDisconnected, "")
	}()
}

// WaitServed waits for the HAP server to stop, which includes the mDNS goodbye:
// without it HomeKit clients keep a stale record of the bridge. End the context
// given to Serve first.
func (hm *HAPManager) WaitServed() {
	select {
	case <-hm.served:
	case <-time.After(stopTimeout):
		slog.Warn("HAP server did not stop in time", "timeout", stopTimeout)
	}
}

func (hm *HAPManager) publishConnectionStatus(status events.ConnectionStatus, errMsg string) {
	hm.eventBus.PublishConnectionStatus(hm.eventClient, events.ConnectionStatusEvent{
		Timestamp: time.Now(),
		Component: string(events.ClientHAP),
		Status:    status,
		Error:     errMsg,
	})
}

func (hm *HAPManager) SetServer(s *hap.Server) {
	hm.server = s
}

func (hm *HAPManager) SetStore(s hap.Store) {
	hm.store = s
}

func (hm *HAPManager) ProcessStateChanges(ctx context.Context) {
	for {
		select {
		case event := <-hm.stateSubscriber.Events():
			slog.Debug("Received state update event", "plug_id", event.PlugID, "on", event.On)
			hm.UpdateState(event)
		case <-ctx.Done():
			return
		}
	}
}

func (hm *HAPManager) publishCommand(plugID string, on bool) {
	if hm.eventBus == nil || hm.eventClient == nil {
		return
	}

	desiredState := on
	hm.eventBus.PublishCommand(hm.eventClient, events.CommandEvent{
		Timestamp:   time.Now(),
		Source:      "homekit",
		PlugID:      plugID,
		CommandType: events.CommandTypeSetPower,
		On:          &desiredState,
	})
	slog.Debug("Published command to eventbus", "plug_id", plugID, "on", on)
}
