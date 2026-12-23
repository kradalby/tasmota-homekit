package config

import (
	"fmt"
	"log/slog"
	"net/netip"
	"os"
	"strings"

	env "github.com/Netflix/go-env"
)

const (
	defaultBridgeName = "tasmota-homekit"
)

// Config holds all environment-driven configuration.
type Config struct {
	// HomeKit listener configuration
	HAPPin         string `env:"TASMOTA_HOMEKIT_HAP_PIN,default=00102003"`
	HAPStoragePath string `env:"TASMOTA_HOMEKIT_HAP_STORAGE_PATH,default=./data/hap"`
	HAPAddr        string `env:"TASMOTA_HOMEKIT_HAP_ADDR,default=0.0.0.0:8080"`

	// Web listener configuration
	WebAddr string `env:"TASMOTA_HOMEKIT_WEB_ADDR,default=0.0.0.0:8081"`

	// Embedded MQTT listener configuration
	MQTTAddr string `env:"TASMOTA_HOMEKIT_MQTT_ADDR,default=0.0.0.0:1883"`

	// Tailscale configuration
	BridgeName        string `env:"TASMOTA_HOMEKIT_BRIDGE_NAME"`
	TailscaleHostname string `env:"TASMOTA_HOMEKIT_TS_HOSTNAME"`
	TailscaleAuthKey  string `env:"TASMOTA_HOMEKIT_TS_AUTHKEY"`
	TailscaleStateDir string `env:"TASMOTA_HOMEKIT_TS_STATE_DIR,default=./data/tailscale"`

	// Logging options
	LogLevel  string `env:"TASMOTA_HOMEKIT_LOG_LEVEL,default=info"`
	LogFormat string `env:"TASMOTA_HOMEKIT_LOG_FORMAT,default=json"`

	// Plugs configuration file
	PlugsConfigPath string `env:"TASMOTA_HOMEKIT_PLUGS_CONFIG,default=./plugs.hujson"`

	hapAddr  netip.AddrPort
	webAddr  netip.AddrPort
	mqttAddr netip.AddrPort
}

// Load reads configuration from the environment.
func Load() (*Config, error) {
	var cfg Config
	if _, err := env.UnmarshalFromEnviron(&cfg); err != nil {
		return nil, fmt.Errorf("failed to parse environment variables: %w", err)
	}

	cfg.applyNameDefaults()

	if err := cfg.Validate(); err != nil {
		return nil, err
	}

	return &cfg, nil
}

// Validate ensures basic correctness of the configuration.
func (c *Config) Validate() error {
	if len(c.HAPPin) != 8 {
		return fmt.Errorf("HAP PIN must be exactly 8 digits")
	}
	if c.BridgeName == "" {
		return fmt.Errorf("BridgeName cannot be empty")
	}
	if err := c.parseListenerAddrs(); err != nil {
		return err
	}
	if c.PlugsConfigPath == "" {
		return fmt.Errorf("PlugsConfigPath cannot be empty")
	}
	if err := validateLogLevel(c.LogLevel); err != nil {
		return err
	}
	if err := validateLogFormat(c.LogFormat); err != nil {
		return err
	}
	if c.TailscaleStateDir == "" {
		return fmt.Errorf("TailscaleStateDir cannot be empty")
	}
	return nil
}

func (c *Config) parseListenerAddrs() error {
	var err error
	if c.hapAddr, err = parseListenAddr(c.HAPAddr); err != nil {
		return fmt.Errorf("invalid HAP addr %q: %w", c.HAPAddr, err)
	}
	if c.webAddr, err = parseListenAddr(c.WebAddr); err != nil {
		return fmt.Errorf("invalid web addr %q: %w", c.WebAddr, err)
	}
	if c.mqttAddr, err = parseListenAddr(c.MQTTAddr); err != nil {
		return fmt.Errorf("invalid MQTT addr %q: %w", c.MQTTAddr, err)
	}
	return nil
}

// parseListenAddr also takes the ":8081" form, which netip rejects.
func parseListenAddr(addr string) (netip.AddrPort, error) {
	if strings.HasPrefix(addr, ":") {
		addr = "[::]" + addr
	}
	return netip.ParseAddrPort(addr)
}

// HAPAddrPort returns the parsed HAP listener address.
func (c *Config) HAPAddrPort() netip.AddrPort {
	return c.hapAddr
}

// WebAddrPort returns the parsed web listener address.
func (c *Config) WebAddrPort() netip.AddrPort {
	return c.webAddr
}

// MQTTAddrPort returns the parsed MQTT listener address.
func (c *Config) MQTTAddrPort() netip.AddrPort {
	return c.mqttAddr
}

func (c *Config) applyNameDefaults() {
	tsHostnameSet := envVarSet("TASMOTA_HOMEKIT_TS_HOSTNAME")
	bridgeNameSet := envVarSet("TASMOTA_HOMEKIT_BRIDGE_NAME")

	base := defaultBridgeName
	switch {
	case tsHostnameSet:
		base = c.TailscaleHostname
	case bridgeNameSet:
		base = c.BridgeName
	case c.TailscaleHostname != "":
		base = c.TailscaleHostname
	case c.BridgeName != "":
		base = c.BridgeName
	}

	if !tsHostnameSet {
		if c.TailscaleHostname == "" {
			c.TailscaleHostname = base
		} else {
			base = c.TailscaleHostname
		}
	}
	if !bridgeNameSet {
		c.BridgeName = base
	}
}

// SetListenerAddrsForTesting overrides listener addresses in tests.
func (c *Config) SetListenerAddrsForTesting(hap, web, mqtt string) {
	c.hapAddr = netip.MustParseAddrPort(hap)
	c.webAddr = netip.MustParseAddrPort(web)
	c.mqttAddr = netip.MustParseAddrPort(mqtt)
}

func validateLogLevel(level string) error {
	var l slog.Level
	if err := l.UnmarshalText([]byte(level)); err != nil {
		return fmt.Errorf("invalid log level %q: %w", level, err)
	}
	return nil
}

func validateLogFormat(format string) error {
	switch format {
	case "json", "console":
		return nil
	default:
		return fmt.Errorf("invalid log format %q, must be 'json' or 'console'", format)
	}
}

func envVarSet(key string) bool {
	if key == "" {
		return false
	}
	_, ok := os.LookupEnv(key)
	return ok
}
