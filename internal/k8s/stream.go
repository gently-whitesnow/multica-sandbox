package k8s

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"sync"
	"time"
)

const exitGrace = 10 * time.Second

func (r *run) Stream(ctx context.Context, args []string, env map[string]string, converse func(io.Writer, io.Reader) error) error {
	return r.StreamStderr(ctx, args, env, nil, converse)
}

func (r *run) StreamStderr(ctx context.Context, args []string, env map[string]string, stderr io.Writer, converse func(io.Writer, io.Reader) error) error {
	if err := r.backend.leader.Err(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	command, header, err := execInput(args, env)
	if err != nil {
		return err
	}
	if stderr != nil {
		sink := &stderrSink{writer: stderr}
		defer sink.close()
		stderr = sink
	}
	// Task cancellation allows protocol exchange while the Lease is held.
	err, failed := stream(ctx, r.backend.leader, exitGrace, header, converse, func(ctx context.Context, stdin io.Reader, stdout io.Writer) error {
		return r.call(ctx, command, stdin, stdout, stderr)
	})
	return r.execFailure(ctx, err, failed)
}

func stream(ctx, leader context.Context, grace time.Duration, header []byte, converse func(io.Writer, io.Reader) error,
	execute func(context.Context, io.Reader, io.Writer) error) (error, bool) {
	transport, cancel := context.WithCancel(leader)
	defer cancel()
	stop := context.AfterFunc(ctx, func() {
		timer := time.AfterFunc(grace, cancel)
		context.AfterFunc(transport, func() { timer.Stop() })
	})
	defer stop()
	input, stdin := io.Pipe()
	stdout, output := io.Pipe()
	defer input.Close()
	defer stdin.Close()
	defer stdout.Close()
	defer output.Close()
	agent := make(chan error, 1)
	dialogue := make(chan error, 1)
	go func() {
		err := execute(transport, io.MultiReader(bytes.NewReader(header), input), output)
		_ = input.Close()
		_ = output.Close()
		agent <- err
	}()
	go func() {
		err := converse(stdin, stdout)
		_ = stdin.Close()
		// Drain after the callback so extra output cannot block the remote exit.
		dialogue <- err
		_, _ = io.Copy(io.Discard, stdout)
	}()
	return awaitStream(transport, grace, agent, dialogue)
}

func awaitStream(ctx context.Context, grace time.Duration, agent, dialogue <-chan error) (error, bool) {
	var commandErr, callbackErr error
	var deadline <-chan time.Time
	for agent != nil || dialogue != nil {
		select {
		case e := <-agent:
			commandErr, agent = e, nil
		case e := <-dialogue:
			callbackErr, dialogue = e, nil
			timer := time.NewTimer(grace)
			defer timer.Stop()
			deadline = timer.C
		case <-deadline:
			return callbackErr, callbackErr != nil || commandErr != nil
		case <-ctx.Done():
			return ctx.Err(), true
		}
	}
	if callbackErr != nil {
		return callbackErr, true
	}
	if commandErr != nil {
		return fmt.Errorf("agent execution failed; output withheld"), true
	}
	return nil, false
}

// The remote executor can finish unwinding stream goroutines after context
// cancellation. Stop forwarding writes before returning the sink to the caller.
type stderrSink struct {
	mu     sync.Mutex
	writer io.Writer
}

func (s *stderrSink) Write(data []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.writer == nil {
		return len(data), nil
	}
	return s.writer.Write(data)
}

func (s *stderrSink) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.writer = nil
}
