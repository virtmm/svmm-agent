package agent

import (
	"context"
	"errors"
	"io"

	"go.uber.org/zap"

	"github.com/virtmm/svmm-agent/internal/commands"
	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
)

const (
	// consoleChunk bounds one frame; noVNC reads are small, framebuffer updates are not.
	consoleChunk = 32 * 1024
)

// runConsole relays one console session: it connects to the VM's console (VNC or serial),
// opens the ConsoleTunnel stream, introduces itself with the session key and then
// copies bytes both ways until either side ends. The agent only ever dials the
// endpoint it read from the VM's own XML, never an address from the server.
func (a *Agent) runConsole(ctx context.Context, c commands.Console) {
	log := a.opts.Logger.With(zap.String("console", c.Label))

	local, err := c.Open(ctx)
	if err != nil {
		log.Warn("console: cannot reach the VM", zap.Error(err))
		return
	}
	defer func() { _ = local.Close() }()

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	tunnel, err := a.client.ConsoleTunnel(ctx)
	if err != nil {
		log.Warn("console: cannot open the tunnel", zap.Error(err))
		return
	}
	// The key is a secret: it is sent, never logged.
	if err := tunnel.Send(&agentv1.ConsoleFrame{SessionKey: c.SessionKey}); err != nil {
		log.Warn("console: tunnel refused", zap.Error(err))
		return
	}
	log.Info("console opened")

	done := make(chan error, 2)

	// VM -> server
	go func() {
		buf := make([]byte, consoleChunk)
		for {
			n, err := local.Read(buf)
			if n > 0 {
				if serr := tunnel.Send(&agentv1.ConsoleFrame{Data: append([]byte(nil), buf[:n]...)}); serr != nil {
					done <- serr
					return
				}
			}
			if err != nil {
				done <- err
				return
			}
		}
	}()

	// server -> VM
	go func() {
		for {
			frame, err := tunnel.Recv()
			if err != nil {
				done <- err
				return
			}
			if len(frame.GetData()) == 0 {
				continue
			}
			if _, err := local.Write(frame.GetData()); err != nil {
				done <- err
				return
			}
		}
	}()

	err = <-done
	_ = tunnel.CloseSend()
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, context.Canceled) {
		log.Info("console closed", zap.Error(err))
		return
	}
	log.Info("console closed")
}
