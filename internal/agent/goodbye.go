package agent

import (
	"context"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/virtmm/svmm-proto/events"
	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
)

// goodbyeTimeout bounds how long the agent waits to hand its goodbye to the stream when it stops.
const goodbyeTimeout = 2 * time.Second

// farewell tells the server the agent is leaving on purpose. It reports whether the stream is
// still usable (the goodbye went out, or there was none to send); when it is not, the caller
// must not touch it, since a blocked send holds the stream.
func (a *Agent) farewell(out *sender) bool {
	g := &agentv1.Goodbye{Reason: agentv1.Goodbye_REASON_AGENT_RESTART}
	if a.opts.Goodbye != nil {
		if custom := a.opts.Goodbye(); custom != nil {
			g = custom
		}
	}
	ev, err := events.NewGoodbye(a.Source(), g, time.Now())
	if err != nil {
		return true
	}
	done := make(chan error, 1)
	go func() { done <- out.send(ev) }()
	select {
	case err := <-done:
		if err != nil {
			a.opts.Logger.Debug("goodbye not sent", zap.Error(err))
		}
		return true
	case <-time.After(goodbyeTimeout):
		a.opts.Logger.Warn("goodbye not sent in time")
		return false
	}
}

// ParseGoodbyeReason reads the value of -goodbye-reason: reboot, poweroff, maintenance or
// agent_restart (case and dashes do not matter). ok is false for anything else, and for an empty
// string, which means "find out".
func ParseGoodbyeReason(s string) (agentv1.Goodbye_Reason, bool) {
	switch strings.ToLower(strings.ReplaceAll(strings.TrimSpace(s), "-", "_")) {
	case "reboot":
		return agentv1.Goodbye_REASON_REBOOT, true
	case "poweroff", "power_off", "halt":
		return agentv1.Goodbye_REASON_POWEROFF, true
	case "maintenance":
		return agentv1.Goodbye_REASON_MAINTENANCE, true
	case "agent_restart", "restart":
		return agentv1.Goodbye_REASON_AGENT_RESTART, true
	}
	return agentv1.Goodbye_REASON_UNSPECIFIED, false
}

// GoodbyeFunc returns the Options.Goodbye of an agent: a fixed reason when override names one,
// otherwise whatever detect finds out when the agent stops (DetectShutdown by default). expected
// is how long the agent says it will be away; 0 means unknown.
func GoodbyeFunc(override string, expected time.Duration, detect func() agentv1.Goodbye_Reason) func() *agentv1.Goodbye {
	if detect == nil {
		detect = DetectShutdown
	}
	fixed, ok := ParseGoodbyeReason(override)
	return func() *agentv1.Goodbye {
		reason, why := fixed, "configured: "+override
		if !ok {
			reason, why = detect(), "stopping"
		}
		return &agentv1.Goodbye{Reason: reason, Message: why, ExpectedSeconds: uint32(max(expected, 0) / time.Second)}
	}
}

// DetectShutdown tells why the agent is being stopped: the host is rebooting or powering off when
// systemd has such a job queued, otherwise only the agent is restarting.
func DetectShutdown() agentv1.Goodbye_Reason {
	if runtime.GOOS != "linux" {
		return agentv1.Goodbye_REASON_AGENT_RESTART
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "systemctl", "list-jobs", "--no-legend").Output()
	if err != nil {
		return agentv1.Goodbye_REASON_AGENT_RESTART
	}
	return reasonFromJobs(string(out))
}

// reasonFromJobs reads the output of `systemctl list-jobs`: a reboot.target job (or its
// kexec relatives) is a reboot, poweroff.target and halt.target a power off.
func reasonFromJobs(jobs string) agentv1.Goodbye_Reason {
	reason := agentv1.Goodbye_REASON_AGENT_RESTART
	for _, line := range strings.Split(jobs, "\n") {
		switch {
		case strings.Contains(line, "reboot.target"), strings.Contains(line, "kexec.target"):
			return agentv1.Goodbye_REASON_REBOOT
		case strings.Contains(line, "poweroff.target"), strings.Contains(line, "halt.target"):
			reason = agentv1.Goodbye_REASON_POWEROFF
		}
	}
	return reason
}
