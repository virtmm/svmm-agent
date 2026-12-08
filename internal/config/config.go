// Package config loads the agent configuration.
//
// Priority (highest first): command-line flags > environment variables > defaults.
package config

import (
	"flag"
	"fmt"
	"os"
	"time"
)

// Config is the agent configuration.
type Config struct {
	// ServerAddr is the host:port of the SVMM gRPC server.
	ServerAddr string
	// AgentID uniquely identifies this agent. Defaults to "svma-<hostname>".
	AgentID string
	// HeartbeatInterval is the time between heartbeats.
	HeartbeatInterval time.Duration
	// UsageInterval is the time between usage reports; zero disables them.
	UsageInterval time.Duration
	// Insecure disables TLS. Only for development: anyone who can reach the server's
	// port can then claim any agent identity.
	Insecure bool
	// TLSCert, TLSKey and TLSCA are the agent's certificate, its key and the CA
	// that signed the server certificate (mutual TLS). The certificate's common
	// name must be the agent id.
	TLSCert, TLSKey, TLSCA string
	// TLSServerName is the name to check the server certificate against, when it is not the
	// host of ServerAddr (connecting by IP address, or through a tunnel). Empty: the host.
	TLSServerName string
	// LibvirtURI is the libvirt connection, for example qemu:///system. Empty
	// means the platform default (see libvirt.DefaultURI).
	LibvirtURI string
}

// Defaults.
const (
	DefaultServerAddr        = "localhost:50051"
	DefaultHeartbeatInterval = 30 * time.Second
	DefaultUsageInterval     = 10 * time.Second

	// DefaultPKIDir holds agent.crt, agent.key and ca.crt unless told otherwise.
	DefaultPKIDir = "/etc/svmm-agent/pki"
)

// Load parses args (without the program name) and the environment.
func Load(args []string, getenv func(string) string, hostname func() (string, error)) (Config, error) {
	cfg := Config{
		ServerAddr:        firstNonEmpty(getenv("SVMM_SERVER_ADDR"), DefaultServerAddr),
		AgentID:           getenv("AGENT_ID"),
		HeartbeatInterval: DefaultHeartbeatInterval,
		UsageInterval:     DefaultUsageInterval,
		Insecure:          getenv("SVMM_INSECURE") == "true",
		LibvirtURI:        getenv("LIBVIRT_URI"),
		TLSCert:           firstNonEmpty(getenv("SVMM_TLS_CERT"), DefaultPKIDir+"/agent.crt"),
		TLSKey:            firstNonEmpty(getenv("SVMM_TLS_KEY"), DefaultPKIDir+"/agent.key"),
		TLSCA:             firstNonEmpty(getenv("SVMM_TLS_CA"), DefaultPKIDir+"/ca.crt"),
		TLSServerName:     getenv("SVMM_TLS_SERVER_NAME"),
	}
	if v := getenv("HEARTBEAT_INTERVAL"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return Config{}, fmt.Errorf("HEARTBEAT_INTERVAL: %w", err)
		}
		cfg.HeartbeatInterval = d
	}

	if v := getenv("USAGE_INTERVAL"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d < 0 {
			return Config{}, fmt.Errorf("USAGE_INTERVAL: not a duration of zero or more: %q", v)
		}
		cfg.UsageInterval = d
	}

	fs := flag.NewFlagSet("svmm-agent", flag.ContinueOnError)
	fs.StringVar(&cfg.ServerAddr, "server", cfg.ServerAddr, "SVMM gRPC server address")
	fs.StringVar(&cfg.AgentID, "agent-id", cfg.AgentID, "agent ID (default svma-<hostname>)")
	fs.DurationVar(&cfg.HeartbeatInterval, "heartbeat-interval", cfg.HeartbeatInterval, "heartbeat interval")
	fs.DurationVar(&cfg.UsageInterval, "usage-interval", cfg.UsageInterval, "interval of VM CPU and memory usage reports (0 disables)")
	fs.BoolVar(&cfg.Insecure, "insecure", cfg.Insecure, "disable TLS (development only)")
	fs.StringVar(&cfg.TLSCert, "tls-cert", cfg.TLSCert, "agent certificate (PEM); its common name must be the agent id")
	fs.StringVar(&cfg.TLSKey, "tls-key", cfg.TLSKey, "agent private key (PEM)")
	fs.StringVar(&cfg.TLSCA, "tls-ca", cfg.TLSCA, "CA that signed the server certificate (PEM); the only CA trusted")
	fs.StringVar(&cfg.TLSServerName, "tls-server-name", cfg.TLSServerName, "name to check the server certificate against, when not the host of -server")
	fs.StringVar(&cfg.LibvirtURI, "libvirt-uri", cfg.LibvirtURI, "libvirt URI (default qemu:///system, qemu:///session on macOS)")
	if err := fs.Parse(args); err != nil {
		return Config{}, err
	}
	if cfg.UsageInterval < 0 {
		return Config{}, fmt.Errorf("usage-interval must not be negative")
	}

	if cfg.AgentID == "" {
		h, err := hostname()
		if err != nil {
			return Config{}, fmt.Errorf("determining hostname: %w", err)
		}
		cfg.AgentID = "svma-" + h
	}
	if cfg.HeartbeatInterval <= 0 {
		return Config{}, fmt.Errorf("heartbeat interval must be positive, got %s", cfg.HeartbeatInterval)
	}
	return cfg, nil
}

// FromOS loads the configuration from os.Args and the process environment.
func FromOS() (Config, error) {
	return Load(os.Args[1:], os.Getenv, os.Hostname)
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}
