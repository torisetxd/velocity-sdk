package provider

import (
	"context"
	"errors"
)

// ErrToolInterrupted stops the current host tool batch without cancelling the ACP session.
var ErrToolInterrupted = errors.New("host tools interrupted by rapid steer")

type acpSteering struct {
	stream *acpStream
	wake   steerSignal
	cancel context.CancelCauseFunc
}

func (s *acpStream) bindSteering() *acpSteering {
	a := &acpSteering{stream: s}
	if s.canSteer() && s.lease.bridge.BindRapidSteer != nil {
		a.wake = make(steerSignal)
		s.lease.bridge.BindRapidSteer(func(ctx context.Context) bool {
			return a.wake.notify(ctx, s.done)
		})
	}
	return a
}

func (a *acpSteering) close() {
	if a.wake != nil {
		a.stream.lease.bridge.BindRapidSteer(nil)
	}
	if a.cancel != nil {
		a.cancel(nil)
	}
}

func (a *acpSteering) bindTools() {
	s := a.stream
	if s.lease.tools == nil {
		return
	}
	ctx, cancel := context.WithCancelCause(s.ctx)
	s.lease.tools.bind(ctx, s.lease.bridge.Execute, nil)
	if a.cancel != nil {
		a.cancel(ErrToolInterrupted)
	}
	a.cancel = cancel
}

func (a *acpSteering) prompt(rapid bool) ([]map[string]any, error) {
	s := a.stream
	prompt := s.lease.bridge.Steer(s.ctx)
	if len(prompt) == 0 {
		return nil, nil
	}
	blocks, err := s.conn.init.promptBlocks("", nil, claudeBlocks(prompt))
	if err == nil && rapid {
		a.bindTools()
	}
	return blocks, err
}
