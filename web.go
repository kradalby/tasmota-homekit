package tasmotahomekit

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/chasefleming/elem-go"
	"github.com/chasefleming/elem-go/attrs"
	"github.com/kradalby/kra/assets"
	"github.com/kradalby/kra/htmx"
	"github.com/kradalby/kra/htmxjs"
	"github.com/kradalby/kra/web"
	"tailscale.com/util/eventbus"

	"github.com/kradalby/tasmota-homekit/events"
	"github.com/kradalby/tasmota-homekit/plugs"
)

//go:embed assets
var assetFS embed.FS

type plugStateProvider interface {
	Snapshot() map[string]struct {
		Plug  plugs.Plug
		State plugs.State
	}
	Plug(string) (plugs.Plug, plugs.State, bool)
}

type PlugController interface {
	SetPower(ctx context.Context, plugID string, on bool) error
	RefreshAll(ctx context.Context)
}

// stopTimeout bounds the wait for each server, so that a wedged one cannot hold
// the stop. It leaves room for kra's drain and for the tailnet node to close.
const stopTimeout = 10 * time.Second

// WebServer manages the web UI
type WebServer struct {
	logger           *slog.Logger
	kraweb           *web.KraWeb
	plugProvider     plugStateProvider
	controller       PlugController
	eventLog         []string
	eventLogMu       sync.Mutex
	eventBus         *events.Bus
	client           *eventbus.Client
	stateSubscriber  *eventbus.Subscriber[events.StateUpdateEvent]
	statusSubscriber *eventbus.Subscriber[events.ConnectionStatusEvent]
	connectionState  map[string]events.ConnectionStatusEvent
	statusMu         sync.RWMutex
	sseClients       map[chan events.StateUpdateEvent]struct{}
	sseClientsMu     sync.RWMutex
	hapPin           string
	qrCode           string
	static           *assets.Set

	// done is closed by Close to wake handlers that outlive the server.
	done      chan struct{}
	closeOnce sync.Once

	// served is closed once the server has drained; nil if none was started.
	served chan struct{}

	// ctx is the one given to Start; streams end with it.
	ctx context.Context
}

// NewWebServer creates a new web server
func NewWebServer(logger *slog.Logger, plugProvider plugStateProvider, controller PlugController, bus *events.Bus, kraweb *web.KraWeb, hapPin, qrCode string) *WebServer {
	client, err := bus.Client(events.ClientWeb)
	if err != nil {
		panic(fmt.Sprintf("failed to create web client: %v", err))
	}

	static, err := assets.New(assetFS, assets.Config{Prefix: "/static/", Roots: []string{"assets"}})
	if err != nil {
		panic(fmt.Sprintf("failed to load assets: %v", err))
	}

	return &WebServer{
		logger:           logger,
		kraweb:           kraweb,
		plugProvider:     plugProvider,
		controller:       controller,
		eventLog:         make([]string, 0, 100),
		eventBus:         bus,
		client:           client,
		stateSubscriber:  eventbus.Subscribe[events.StateUpdateEvent](client),
		statusSubscriber: eventbus.Subscribe[events.ConnectionStatusEvent](client),
		connectionState:  make(map[string]events.ConnectionStatusEvent),
		sseClients:       make(map[chan events.StateUpdateEvent]struct{}),
		hapPin:           hapPin,
		qrCode:           qrCode,
		static:           static,
		done:             make(chan struct{}),
		ctx:              context.Background(),
	}
}

// registerRoutes mounts the web UI. Paths stay in step with nefit-homekit;
// /metrics comes from kraweb, on the tailnet listener only. The index matches
// "/" alone: it refreshes every plug, which a stray path must not trigger.
func (ws *WebServer) registerRoutes(mux interface{ Handle(string, http.Handler) }) {
	mux.Handle("/{$}", http.HandlerFunc(ws.HandleIndex))
	mux.Handle("/toggle/", http.HandlerFunc(ws.HandleToggle))
	mux.Handle("/events", http.HandlerFunc(ws.HandleSSE))
	mux.Handle("/health", http.HandlerFunc(ws.HandleHealth))
	mux.Handle("/qrcode", http.HandlerFunc(ws.HandleQRCode))
	mux.Handle("/debug/eventbus", http.HandlerFunc(ws.HandleEventBusDebug))
	mux.Handle("GET /static/", ws.static.Handler())
	mux.Handle("GET "+htmxjs.Prefix, htmxjs.Handler())
}

// LogEvent adds an event to the log
func (ws *WebServer) LogEvent(event string) {
	ws.eventLogMu.Lock()
	defer ws.eventLogMu.Unlock()

	ws.eventLog = append(ws.eventLog, fmt.Sprintf("%s: %s", time.Now().Format("15:04:05"), event))
	if len(ws.eventLog) > 100 {
		ws.eventLog = ws.eventLog[1:]
	}
}

// recentEvents returns up to n of the most recent log entries, newest first.
// Handlers run concurrently with LogEvent, so they must copy under the lock
// rather than range over the live slice.
func (ws *WebServer) recentEvents(n int) []string {
	ws.eventLogMu.Lock()
	defer ws.eventLogMu.Unlock()

	if n > len(ws.eventLog) {
		n = len(ws.eventLog)
	}

	out := make([]string, 0, n)
	for _, entry := range slices.Backward(ws.eventLog[len(ws.eventLog)-n:]) {
		out = append(out, entry)
	}

	return out
}

func (ws *WebServer) Start(ctx context.Context) {
	ws.ctx = ctx
	go ws.processStateChanges(ctx)
	go ws.processConnectionStatuses(ctx)
	ws.publishConnectionStatus(events.ConnectionStatusConnecting, "")

	if ws.kraweb == nil {
		return
	}

	ws.served = make(chan struct{})
	go func() {
		defer close(ws.served)

		ws.logger.Info("Starting web interface")
		ws.publishConnectionStatus(events.ConnectionStatusConnected, "")
		if err := ws.kraweb.ListenAndServe(ctx); err != nil {
			ws.logger.Error("Web server error", slog.Any("error", err))
			if errors.Is(err, context.Canceled) {
				ws.publishConnectionStatus(events.ConnectionStatusDisconnected, "")
			} else {
				ws.publishConnectionStatus(events.ConnectionStatusFailed, err.Error())
			}
			return
		}
		ws.publishConnectionStatus(events.ConnectionStatusDisconnected, "")
	}()
}

// Close waits for the requests in flight, then releases what the handlers use.
// End the context given to Start first: that is what stops the server.
func (ws *WebServer) Close() {
	ws.closeOnce.Do(func() {
		close(ws.done)

		if ws.served != nil {
			select {
			case <-ws.served:
			case <-time.After(stopTimeout):
				ws.logger.Warn("Web server did not stop in time", slog.Duration("timeout", stopTimeout))
			}
		}

		ws.stateSubscriber.Close()
		ws.statusSubscriber.Close()

		// Unregister the SSE clients so broadcasts stop, but leave the channels
		// open: each HandleSSE owns its own channel and closes it on return.
		ws.sseClientsMu.Lock()
		ws.sseClients = make(map[chan events.StateUpdateEvent]struct{})
		ws.sseClientsMu.Unlock()
	})
}

func (ws *WebServer) publishConnectionStatus(status events.ConnectionStatus, errMsg string) {
	if ws.eventBus == nil || ws.client == nil {
		return
	}

	ws.eventBus.PublishConnectionStatus(ws.client, events.ConnectionStatusEvent{
		Timestamp: time.Now(),
		Component: "web",
		Status:    status,
		Error:     errMsg,
	})
}

func (ws *WebServer) processStateChanges(ctx context.Context) {
	for {
		select {
		case event := <-ws.stateSubscriber.Events():
			ws.logger.Debug("Web UI: State change received", "plug_id", event.PlugID, "on", event.On)
			ws.broadcastSSE(event)
		case <-ctx.Done():
			return
		}
	}
}

func (ws *WebServer) processConnectionStatuses(ctx context.Context) {
	for {
		select {
		case event := <-ws.statusSubscriber.Events():
			ws.statusMu.Lock()
			ws.connectionState[event.Component] = event
			ws.statusMu.Unlock()
		case <-ctx.Done():
			return
		}
	}
}

// broadcastSSE sends state updates to connected clients.
func (ws *WebServer) broadcastSSE(event events.StateUpdateEvent) {
	ws.sseClientsMu.RLock()
	defer ws.sseClientsMu.RUnlock()

	for client := range ws.sseClients {
		select {
		case client <- event:
		default:
		}
	}
}

func (ws *WebServer) snapshotState() []events.StateUpdateEvent {
	snapshot := ws.plugProvider.Snapshot()

	out := make([]events.StateUpdateEvent, 0, len(snapshot))
	for _, id := range slices.Sorted(maps.Keys(snapshot)) {
		out = append(out, snapshot[id].State.Event("snapshot"))
	}

	return out
}

func (ws *WebServer) snapshotStatuses() []events.ConnectionStatusEvent {
	ws.statusMu.RLock()
	defer ws.statusMu.RUnlock()

	statuses := make([]events.ConnectionStatusEvent, 0, len(ws.connectionState))
	for _, evt := range ws.connectionState {
		statuses = append(statuses, evt)
	}

	slices.SortFunc(statuses, func(a, b events.ConnectionStatusEvent) int {
		return strings.Compare(a.Component, b.Component)
	})

	return statuses
}

// renderPage renders a basic HTML page
func (ws *WebServer) renderPage(title string, content elem.Node) string {
	page := elem.Html(
		attrs.Props{},
		elem.Head(
			attrs.Props{},
			elem.Meta(attrs.Props{attrs.Charset: "utf-8"}),
			elem.Meta(attrs.Props{attrs.Name: "viewport", attrs.Content: "width=device-width, initial-scale=1"}),
			elem.Title(attrs.Props{}, elem.Text(title)),
			elem.Link(attrs.Props{attrs.Rel: "stylesheet", attrs.Href: ws.static.URL("style.css")}),
			htmxjs.Script(),
			elem.Script(attrs.Props{attrs.Src: ws.static.URL("script.js")}),
		),
		elem.Body(attrs.Props{}, content),
	)
	return page.Render()
}

// renderPlugCard renders a single plug card element
func (ws *WebServer) renderPlugCard(plugID string, info plugs.Plug, state plugs.State) elem.Node {
	statusClass := "off"
	statusText := "OFF"
	buttonClass := "on" // Green for Turn On
	buttonText := "Turn On"
	buttonAction := "on"

	if state.On {
		statusClass = "on"
		statusText = "ON"
		buttonClass = "off" // Red for Turn Off
		buttonText = "Turn Off"
		buttonAction = "off"
	}

	connectionIndicator, connectionText := plugs.Connection(state.LastSeen)

	// Icon selection
	icon := "🔌" // Default plug icon
	if info.Type == "bulb" {
		icon = "💡"
	}

	// Build children for the main card div
	cardChildren := []elem.Node{
		elem.Div(
			attrs.Props{attrs.Class: "plug-header"},
			elem.Div(attrs.Props{attrs.Class: "plug-icon"}, elem.Text(icon)),
			elem.Div(
				attrs.Props{attrs.Class: "plug-info"},
				elem.Div(attrs.Props{attrs.Class: "plug-name"}, elem.Text(info.Name)),
				elem.Div(
					attrs.Props{attrs.Class: "plug-status"},
					elem.Div(attrs.Props{"data-role": "status-label"}, elem.Text(fmt.Sprintf("Status: %s", statusText))),
					elem.Div(attrs.Props{attrs.Class: "text-sm text-gray-500", "data-role": "last-updated"}, elem.Text(fmt.Sprintf("Last updated: %s", state.LastUpdated.Format("15:04:05")))),
				),
				elem.Div(
					attrs.Props{attrs.Class: "connection-status"},
					elem.Span(attrs.Props{"data-role": "connection-indicator", attrs.Class: "connection-indicator " + connectionIndicator}),
					elem.Span(attrs.Props{"data-role": "connection-text"}, elem.Text(connectionText)),
				),
			),
		),
	}

	if info.Features != nil && info.Features.PowerMonitoring {
		cardChildren = append(cardChildren, elem.Div(
			attrs.Props{attrs.Class: "electrical-stats"},
			elem.Div(
				attrs.Props{attrs.Class: "stat-item"},
				elem.Span(attrs.Props{attrs.Class: "stat-label"}, elem.Text("Power:")),
				elem.Span(
					attrs.Props{attrs.Class: "stat-value", "data-role": "power-value"},
					elem.Text(fmt.Sprintf("%.1f W", state.Power)),
				),
			),
			elem.Div(
				attrs.Props{attrs.Class: "stat-item"},
				elem.Span(attrs.Props{attrs.Class: "stat-label"}, elem.Text("Voltage:")),
				elem.Span(
					attrs.Props{attrs.Class: "stat-value", "data-role": "voltage-value"},
					elem.Text(fmt.Sprintf("%.1f V", state.Voltage)),
				),
			),
			elem.Div(
				attrs.Props{attrs.Class: "stat-item"},
				elem.Span(attrs.Props{attrs.Class: "stat-label"}, elem.Text("Current:")),
				elem.Span(
					attrs.Props{attrs.Class: "stat-value", "data-role": "current-value"},
					elem.Text(fmt.Sprintf("%.2f A", state.Current)),
				),
			),
			elem.Div(
				attrs.Props{attrs.Class: "stat-item"},
				elem.Span(attrs.Props{attrs.Class: "stat-label"}, elem.Text("Energy:")),
				elem.Span(
					attrs.Props{attrs.Class: "stat-value", "data-role": "energy-value"},
					elem.Text(fmt.Sprintf("%.3f kWh", state.Energy)),
				),
			),
		))
	}

	cardChildren = append(cardChildren, elem.Form(
		htmx.HX{
			Post:   "/toggle/" + plugID,
			Target: "#plug-" + plugID,
			Swap:   "outerHTML",
		}.Apply(nil),
		elem.Input(attrs.Props{attrs.Type: "hidden", attrs.Name: "action", attrs.Value: buttonAction, "data-role": "action-input"}),
		elem.Button(
			attrs.Props{attrs.Type: "submit", attrs.Class: buttonClass, "data-role": "toggle-button"},
			elem.Text(buttonText),
		),
	))

	return elem.Div(
		attrs.Props{
			attrs.ID:       "plug-" + plugID,
			attrs.Class:    "plug " + statusClass,
			"data-plug-id": plugID,
		},
		cardChildren...,
	)
}

// HandleIndex renders the main dashboard
func (ws *WebServer) HandleIndex(w http.ResponseWriter, r *http.Request) {
	// Trigger a concurrent refresh of all plugs
	ws.controller.RefreshAll(r.Context())

	var plugElements []elem.Node

	snapshot := ws.plugProvider.Snapshot()
	plugIDs := slices.Sorted(maps.Keys(snapshot))

	for _, id := range plugIDs {
		item := snapshot[id]
		// Skip plugs that are not enabled for Web
		if item.Plug.Web != nil && !*item.Plug.Web {
			continue
		}
		plugElements = append(plugElements, ws.renderPlugCard(id, item.Plug, item.State))
	}

	// Add event log
	var eventElements []elem.Node
	for _, entry := range ws.recentEvents(20) {
		eventElements = append(eventElements, elem.Div(attrs.Props{attrs.Class: "event"}, elem.Text(entry)))
	}

	// Build HomeKit pairing section
	var homekitSection elem.Node
	if ws.hapPin != "" {
		var qrContent []elem.Node
		qrContent = append(
			qrContent,
			elem.Div(
				attrs.Props{attrs.Class: "homekit-pin"},
				elem.Span(attrs.Props{attrs.Class: "homekit-pin-label"}, elem.Text("Setup PIN")),
				elem.Span(attrs.Props{attrs.Class: "homekit-pin-value"}, elem.Text(ws.hapPin)),
			),
		)

		if ws.qrCode != "" {
			qrContent = append(
				qrContent,
				elem.Div(
					attrs.Props{attrs.Class: "qr-code-block"},
					elem.Pre(attrs.Props{attrs.Class: "qr-code"}, elem.Text(ws.qrCode)),
				),
				elem.P(
					attrs.Props{attrs.Class: "homekit-instructions"},
					elem.Text("Scan the QR code from the Home app or camera on your iPhone/iPad."),
				),
			)
		} else {
			qrContent = append(
				qrContent,
				elem.P(
					attrs.Props{attrs.Class: "homekit-instructions"},
					elem.Text("QR code is not available on this host. Use the PIN above in the Home app."),
				),
			)
		}

		qrContent = append(
			qrContent,
			elem.P(
				attrs.Props{attrs.Class: "homekit-instructions"},
				elem.Text("Home app → Add Accessory → More Options → Select \"Tasmota Bridge\"."),
			),
			elem.A(attrs.Props{attrs.Href: "/qrcode", attrs.Class: "homekit-link"}, elem.Text("Open standalone QR view")),
		)

		homekitSection = elem.Details(
			attrs.Props{attrs.Class: "homekit-banner"},
			elem.Summary(
				nil,
				elem.Span(attrs.Props{attrs.Class: "homekit-summary-title"}, elem.Text("HomeKit Pairing")),
				elem.Span(attrs.Props{attrs.Class: "homekit-summary-caption"}, elem.Text("Tap to reveal setup PIN & QR code")),
			),
			elem.Div(attrs.Props{attrs.Class: "homekit-banner-content"}, qrContent...),
		)
	}

	content := elem.Div(
		attrs.Props{},
		elem.H1(attrs.Props{}, elem.Text("Tasmota HomeKit Bridge")),
		elem.P(attrs.Props{}, elem.Text(fmt.Sprintf("Managing %d plugs", len(snapshot)))),
		homekitSection,
		elem.Div(attrs.Props{attrs.Class: "plugs-grid"}, plugElements...),
		elem.Div(
			attrs.Props{attrs.Class: "events"},
			elem.H2(attrs.Props{}, elem.Text("Recent Events")),
			elem.Div(attrs.Props{}, eventElements...),
		),
	)

	w.Header().Set("Content-Type", "text/html")
	if _, err := fmt.Fprint(w, ws.renderPage("Tasmota HomeKit", content)); err != nil {
		ws.logger.Error("Failed to write response", slog.Any("error", err))
	}
}

// HandleToggle handles plug toggle requests
func (ws *WebServer) HandleToggle(w http.ResponseWriter, r *http.Request) {
	// htmx 4 swaps error bodies; without this a failure replaces the card.
	fail := func(msg string, code int) {
		w.Header().Set("HX-Reswap", "none")
		http.Error(w, msg, code)
	}

	if r.Method != http.MethodPost {
		fail("Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	// Extract plug ID from path
	path := strings.TrimPrefix(r.URL.Path, "/toggle/")
	plugID := path

	plug, state, exists := ws.plugProvider.Plug(plugID)
	if !exists {
		fail("Plug not found", http.StatusNotFound)
		return
	}

	// Check if plug is enabled for Web
	if plug.Web != nil && !*plug.Web {
		fail("Plug not available on web", http.StatusNotFound)
		return
	}

	action := r.FormValue("action")
	on := action == "on"

	if err := ws.controller.SetPower(r.Context(), plugID, on); err != nil {
		ws.logger.Error("Failed to set power", "plug_id", plugID, "error", err)
		fail("Failed to set power", http.StatusInternalServerError)
		return
	}

	ws.LogEvent(fmt.Sprintf("Web UI: Toggle %s → %v", plugID, on))

	// If HTMX request, return partial HTML
	if htmx.IsRequest(r) {
		// Fetch updated state immediately
		if updatedPlug, updatedState, ok := ws.plugProvider.Plug(plugID); ok {
			plug = updatedPlug
			state = updatedState
		}

		w.Header().Set("Content-Type", "text/html")
		if _, err := fmt.Fprint(w, ws.renderPlugCard(plugID, plug, state).Render()); err != nil {
			ws.logger.Error("Failed to write response", slog.Any("error", err))
		}
		return
	}

	// Redirect back to index for non-HTMX requests
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// HandleEventBusDebug renders a simple diagnostic view of the current state map.
func (ws *WebServer) HandleEventBusDebug(w http.ResponseWriter, r *http.Request) {
	snapshot := ws.snapshotState()

	ws.sseClientsMu.RLock()
	clientCount := len(ws.sseClients)
	ws.sseClientsMu.RUnlock()

	rows := []elem.Node{
		elem.Tr(
			attrs.Props{},
			elem.Th(attrs.Props{}, elem.Text("Plug ID")),
			elem.Th(attrs.Props{}, elem.Text("Name")),
			elem.Th(attrs.Props{}, elem.Text("On")),
			elem.Th(attrs.Props{}, elem.Text("Last Updated")),
			elem.Th(attrs.Props{}, elem.Text("Last Seen")),
			elem.Th(attrs.Props{}, elem.Text("Connection")),
		),
	}

	for _, evt := range snapshot {
		rows = append(
			rows,
			elem.Tr(
				attrs.Props{},
				elem.Td(attrs.Props{}, elem.Text(evt.PlugID)),
				elem.Td(attrs.Props{}, elem.Text(evt.Name)),
				elem.Td(attrs.Props{}, elem.Text(fmt.Sprintf("%t", evt.On))),
				elem.Td(attrs.Props{}, elem.Text(evt.LastUpdated.Format(time.RFC3339))),
				elem.Td(attrs.Props{}, elem.Text(evt.LastSeen.Format(time.RFC3339))),
				elem.Td(attrs.Props{}, elem.Text(evt.ConnectionNote)),
			),
		)
	}

	statusRows := []elem.Node{
		elem.Tr(
			attrs.Props{},
			elem.Th(attrs.Props{}, elem.Text("Component")),
			elem.Th(attrs.Props{}, elem.Text("Status")),
			elem.Th(attrs.Props{}, elem.Text("Updated")),
			elem.Th(attrs.Props{}, elem.Text("Error")),
		),
	}

	for _, status := range ws.snapshotStatuses() {
		statusRows = append(
			statusRows,
			elem.Tr(
				attrs.Props{},
				elem.Td(attrs.Props{}, elem.Text(status.Component)),
				elem.Td(attrs.Props{}, elem.Text(string(status.Status))),
				elem.Td(attrs.Props{}, elem.Text(status.Timestamp.Format(time.RFC3339))),
				elem.Td(attrs.Props{}, elem.Text(status.Error)),
			),
		)
	}

	content := elem.Div(
		attrs.Props{},
		elem.H1(attrs.Props{}, elem.Text("EventBus Debug")),
		elem.P(attrs.Props{}, elem.Text(fmt.Sprintf("Connected SSE clients: %d", clientCount))),
		elem.Table(attrs.Props{"border": "1", "cellpadding": "4", "cellspacing": "0"}, rows...),
		elem.H2(attrs.Props{}, elem.Text("Component Status")),
		elem.Table(attrs.Props{"border": "1", "cellpadding": "4", "cellspacing": "0"}, statusRows...),
	)

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if _, err := fmt.Fprint(w, ws.renderPage("EventBus Debug", content)); err != nil {
		ws.logger.Error("Failed to write eventbus debug response", slog.Any("error", err))
	}
}

// HandleSSE streams JSON state updates to clients.
func (ws *WebServer) HandleSSE(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "Streaming unsupported", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	clientChan := make(chan events.StateUpdateEvent, 10)

	ws.sseClientsMu.Lock()
	ws.sseClients[clientChan] = struct{}{}
	ws.sseClientsMu.Unlock()

	defer func() {
		ws.sseClientsMu.Lock()
		delete(ws.sseClients, clientChan)
		ws.sseClientsMu.Unlock()
		close(clientChan)
	}()

	// write reports false once the client is gone.
	write := func(evt events.StateUpdateEvent) bool {
		payload, err := json.Marshal(evt)
		if err != nil {
			ws.logger.Error("Failed to marshal SSE payload", slog.Any("error", err))
			return true
		}

		if _, err := fmt.Fprintf(w, "data: %s\n\n", payload); err != nil {
			return false
		}
		flusher.Flush()
		return true
	}

	// The snapshot bypasses clientChan: it can hold more plugs than the
	// channel's buffer, and nothing reads the channel yet.
	for _, evt := range ws.snapshotState() {
		if !write(evt) {
			return
		}
	}

	for {
		select {
		case evt := <-clientChan:
			if !write(evt) {
				return
			}

		case <-r.Context().Done():
			return
		case <-ws.done:
			return
		case <-ws.ctx.Done():
			return
		}
	}
}

// HandleHealth exposes a JSON health summary that matches nefit-homekit.
func (ws *WebServer) HandleHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	snapshot := ws.plugProvider.Snapshot()

	ws.sseClientsMu.RLock()
	sseClients := len(ws.sseClients)
	ws.sseClientsMu.RUnlock()

	resp := struct {
		Status     string    `json:"status"`
		Plugs      int       `json:"plugs"`
		SSEClients int       `json:"sse_clients"`
		Timestamp  time.Time `json:"timestamp"`
	}{
		Status:     "ok",
		Plugs:      len(snapshot),
		SSEClients: sseClients,
		Timestamp:  time.Now(),
	}

	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		ws.logger.Error("Failed to write health response", slog.Any("error", err))
	}
}

// HandleQRCode renders the current HomeKit QR code for terminal access.
func (ws *WebServer) HandleQRCode(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	if ws.qrCode == "" {
		if _, err := fmt.Fprintf(w, "HomeKit PIN: %s\nQR code is not available on this host.\n", ws.hapPin); err != nil {
			ws.logger.Error("failed to render QR fallback", slog.Any("error", err))
		}
		return
	}

	if _, err := fmt.Fprintf(w, "HomeKit PIN: %s\n\n%s\n", ws.hapPin, ws.qrCode); err != nil {
		ws.logger.Error("failed to render QR code", slog.Any("error", err))
	}
}
