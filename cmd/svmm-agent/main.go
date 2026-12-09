// Command svmm-agent is the SVMM compute-node agent.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc"

	"github.com/virtmm/svmm-agent/internal/agent"
	"github.com/virtmm/svmm-agent/internal/config"
	"github.com/virtmm/svmm-agent/internal/libvirt"
	"github.com/virtmm/svmm-agent/internal/profile"
	"github.com/virtmm/svmm-agent/internal/transport"
	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
)

// dumpProfile writes the profile of this host and returns: no server involved.
func dumpProfile(cfg config.Config) error {
	uri := cfg.LibvirtURI
	if uri == "" {
		uri = libvirt.DefaultURI()
	}
	hv := libvirt.New(uri, nil)
	defer hv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	p, err := profile.Capture(ctx, hv)
	if err != nil {
		return err
	}
	return p.Save(cfg.DumpProfile, func(b []byte) error { _, err := os.Stdout.Write(b); return err })
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "svmm-agent:", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.FromOS()
	if err != nil {
		return err
	}
	if cfg.DumpProfile != "" {
		return dumpProfile(cfg)
	}
	logger, err := zap.NewProduction()
	if err != nil {
		return err
	}
	defer func() { _ = logger.Sync() }()

	creds, err := transport.Credentials(transport.Files{Cert: cfg.TLSCert, Key: cfg.TLSKey, CA: cfg.TLSCA, ServerName: cfg.TLSServerName}, cfg.AgentID, cfg.Insecure)
	if err != nil {
		return err
	}
	conn, err := grpc.NewClient(cfg.ServerAddr, grpc.WithTransportCredentials(creds))
	if err != nil {
		return err
	}
	defer conn.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	uri := cfg.LibvirtURI
	if uri == "" {
		uri = libvirt.DefaultURI()
	}
	hv := libvirt.New(uri, nil)
	defer hv.Close()

	if cfg.GoodbyeReason != "" {
		if _, ok := agent.ParseGoodbyeReason(cfg.GoodbyeReason); !ok {
			return fmt.Errorf("goodbye reason %q is not reboot, poweroff, maintenance or agent_restart", cfg.GoodbyeReason)
		}
	}

	a := agent.New(agentv1.NewAgentServiceClient(conn), agent.Options{
		AgentID:           cfg.AgentID,
		HeartbeatInterval: cfg.HeartbeatInterval,
		UsageInterval:     cfg.UsageInterval,
		ResourcesInterval: agent.DefaultResourcesInterval,
		AddressesInterval: agent.DefaultAddressesInterval,
		WatchInterval:     agent.DefaultWatchInterval,
		Hypervisor:        hv,
		Goodbye:           agent.GoodbyeFunc(cfg.GoodbyeReason, cfg.GoodbyeExpected, nil),
		Insecure:          cfg.Insecure,
		Logger:            logger,
	})
	logger.Info("starting", zap.String("agent_id", cfg.AgentID), zap.String("server", cfg.ServerAddr), zap.String("version", agent.Version), zap.String("libvirt_uri", uri))
	if err := a.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		return err
	}
	return nil
}
