package config_test

import (
	"testing"
	"time"

	"github.com/virtmm/svmm-agent/internal/config"
)

func host() (string, error) { return "h1", nil }

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestDefaults(t *testing.T) {
	cfg, err := config.Load(nil, env(nil), host)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ServerAddr != config.DefaultServerAddr || cfg.AgentID != "svma-h1" || cfg.HeartbeatInterval != 30*time.Second || cfg.Insecure {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
}

func TestFlagsOverrideEnv(t *testing.T) {
	cfg, err := config.Load([]string{"-server", "flag:1"}, env(map[string]string{
		"SVMM_SERVER_ADDR": "env:2", "AGENT_ID": "a1", "HEARTBEAT_INTERVAL": "5s", "SVMM_INSECURE": "true",
	}), host)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ServerAddr != "flag:1" || cfg.AgentID != "a1" || cfg.HeartbeatInterval != 5*time.Second || !cfg.Insecure {
		t.Fatalf("unexpected config: %+v", cfg)
	}
}

func TestInvalidInterval(t *testing.T) {
	if _, err := config.Load(nil, env(map[string]string{"HEARTBEAT_INTERVAL": "nope"}), host); err == nil {
		t.Fatal("expected error")
	}
	if _, err := config.Load([]string{"-heartbeat-interval", "0s"}, env(nil), host); err == nil {
		t.Fatal("expected error for zero interval")
	}
}

func TestUsageInterval(t *testing.T) {
	cfg, _ := config.Load(nil, env(nil), host)
	if cfg.UsageInterval != config.DefaultUsageInterval {
		t.Fatalf("default = %v", cfg.UsageInterval)
	}
	cfg, err := config.Load([]string{"-usage-interval", "0s"}, env(nil), host)
	if err != nil || cfg.UsageInterval != 0 {
		t.Fatalf("0 disables: %v %v", cfg.UsageInterval, err)
	}
	cfg, _ = config.Load(nil, env(map[string]string{"USAGE_INTERVAL": "3s"}), host)
	if cfg.UsageInterval.Seconds() != 3 {
		t.Fatalf("env = %v", cfg.UsageInterval)
	}
	for _, bad := range []string{"nope", "-5s"} {
		if _, err := config.Load(nil, env(map[string]string{"USAGE_INTERVAL": bad}), host); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if _, err := config.Load([]string{"-usage-interval", "-1s"}, env(nil), host); err == nil {
		t.Error("negative flag accepted")
	}
}

func TestTLSFilesDefaultToThePKIDirAndCanBeSet(t *testing.T) {
	cfg, err := config.Load(nil, env(nil), host)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.TLSCert != config.DefaultPKIDir+"/agent.crt" || cfg.TLSKey != config.DefaultPKIDir+"/agent.key" || cfg.TLSCA != config.DefaultPKIDir+"/ca.crt" {
		t.Fatalf("defaults: %+v", cfg)
	}

	cfg, err = config.Load([]string{"-tls-ca", "/flag/ca.crt"}, env(map[string]string{"SVMM_TLS_CERT": "/env/a.crt", "SVMM_TLS_KEY": "/env/a.key", "SVMM_TLS_CA": "/env/ca.crt"}), host)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.TLSCert != "/env/a.crt" || cfg.TLSKey != "/env/a.key" || cfg.TLSCA != "/flag/ca.crt" {
		t.Fatalf("overrides: %+v", cfg)
	}

	cfg, err = config.Load([]string{"-tls-server-name", "flag.example"}, env(map[string]string{"SVMM_TLS_SERVER_NAME": "env.example"}), host)
	if err != nil || cfg.TLSServerName != "flag.example" {
		t.Fatalf("server name: %+v %v", cfg, err)
	}
	cfg, _ = config.Load(nil, env(map[string]string{"SVMM_TLS_SERVER_NAME": "env.example"}), host)
	if cfg.TLSServerName != "env.example" {
		t.Fatalf("server name from env: %+v", cfg)
	}
}

func TestGoodbyeSettings(t *testing.T) {
	cfg, err := config.Load(nil, env(nil), host)
	if err != nil || cfg.GoodbyeReason != "" || cfg.GoodbyeExpected != 0 {
		t.Fatalf("defaults: %+v %v", cfg, err)
	}
	cfg, err = config.Load(nil, env(map[string]string{"SVMM_GOODBYE_REASON": "reboot", "SVMM_GOODBYE_EXPECTED_SECONDS": "90"}), host)
	if err != nil || cfg.GoodbyeReason != "reboot" || cfg.GoodbyeExpected != 90*time.Second {
		t.Fatalf("env: %+v %v", cfg, err)
	}
	cfg, err = config.Load([]string{"-dump-profile", "-"}, env(nil), host)
	if err != nil || cfg.DumpProfile != "-" {
		t.Fatalf("dump-profile: %q, %v", cfg.DumpProfile, err)
	}

	cfg, err = config.Load([]string{"-goodbye-reason", "maintenance"}, env(map[string]string{"SVMM_GOODBYE_REASON": "reboot"}), host)
	if err != nil || cfg.GoodbyeReason != "maintenance" {
		t.Fatalf("flag: %+v %v", cfg, err)
	}
	if _, err := config.Load(nil, env(map[string]string{"SVMM_GOODBYE_EXPECTED_SECONDS": "soon"}), host); err == nil {
		t.Fatal("expected an error for a bad number of seconds")
	}
}
