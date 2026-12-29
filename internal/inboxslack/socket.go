package inboxslack

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/tusharbhardwaj/toolyard/internal/goroutines"
)

const (
	pingEvery    = 30 * time.Second
	pingTimeout  = 10 * time.Second
	watchEvery   = 5 * time.Second
	maxBackoff   = time.Minute
	socketWork   = 32 // envelopes handled at the same time
	drainOnClose = 3 * time.Second
)

// socketState is the connection to Slack on this replica.
type socketState struct {
	here  bool // this replica runs RunSocket
	state string
	err   string
}

func (s *Service) setSocket(here bool, state string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.socket = socketState{here: here, state: state}
	if err != nil {
		s.socket.err = err.Error()
	}
}

// RunSocket keeps one Socket Mode connection to Slack while the channel is
// on, until ctx is done. Slack sends every press to one open connection, so
// one replica runs it at a time.
func (s *Service) RunSocket(ctx context.Context) {
	defer s.setSocket(false, "", nil)
	wait := time.Second
	for ctx.Err() == nil {
		c, err := s.config()
		if errors.Is(err, errOff) {
			s.setSocket(true, "off", nil)
			sleep(ctx, watchEvery)
			continue
		}
		if err == nil {
			s.setSocket(true, "connecting", nil)
			started := s.now()
			err = s.listen(ctx, c)
			if s.now().Sub(started) > time.Minute {
				wait = time.Second
			}
		}
		if err == nil || ctx.Err() != nil {
			continue // Slack asked for a new connection, or the app changed
		}
		s.log.Warn("the connection to Slack ended", "err", err, "retry_in", wait)
		s.setSocket(true, "error", err)
		sleep(ctx, wait)
		wait = min(wait*2, maxBackoff)
	}
}

// Wait waits for the presses in progress until ctx is done, so that a
// gateway that stops does not cut a decision off.
func (s *Service) Wait(ctx context.Context) {
	if left := s.work.Wait(ctx); len(left) > 0 {
		s.log.Warn("presses are still in progress at the shutdown", "running", left)
	}
}

func sleep(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

type envelope struct {
	ID      string          `json:"envelope_id"`
	Type    string          `json:"type"`
	Payload json.RawMessage `json:"payload"`
	Reason  string          `json:"reason"`
}

// listen runs one connection. It returns nil when a new connection must be
// opened at once.
func (s *Service) listen(ctx context.Context, c *config) error {
	address, err := c.openSocket(ctx)
	if err != nil {
		return err
	}
	dctx, dcancel := context.WithTimeout(ctx, callTimeout)
	conn, _, err := websocket.Dial(dctx, address, &websocket.DialOptions{HTTPClient: c.http})
	dcancel()
	if err != nil {
		return fmt.Errorf("slack socket: %w", err)
	}
	defer conn.CloseNow()
	conn.SetReadLimit(maxResponse)

	// rctx ends the read loop: a dead connection, or a changed app.
	rctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	go s.keepAlive(rctx, conn, c, cancel)

	var work sync.WaitGroup
	slots := make(chan struct{}, socketWork)
	defer func() {
		// Let the presses in progress send their acknowledgement.
		done := make(chan struct{})
		go func() { work.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(drainOnClose):
		}
	}()
	ended := func() error { // why rctx is done
		if cause := context.Cause(rctx); !errors.Is(cause, errAppChanged) {
			return cause
		}
		return nil
	}
	reply := func(ctx context.Context, id string, answer map[string]any) {
		if id == "" {
			return
		}
		m := map[string]any{"envelope_id": id}
		if answer != nil {
			m["payload"] = answer
		}
		b, err := json.Marshal(m)
		if err == nil {
			wctx, wcancel := context.WithTimeout(ctx, pingTimeout)
			defer wcancel()
			err = conn.Write(wctx, websocket.MessageText, b)
		}
		if err != nil {
			s.log.Warn("a press was not acknowledged", "err", err)
		}
	}
	for {
		_, frame, err := conn.Read(rctx)
		if rctx.Err() != nil {
			return ended()
		}
		if err != nil {
			return fmt.Errorf("slack socket: %w", err)
		}
		received := time.Now()
		var env envelope
		if json.Unmarshal(frame, &env) != nil {
			continue
		}
		switch env.Type {
		case "hello":
			s.setSocket(true, "connected", nil)
			continue
		case "disconnect":
			if env.Reason == "link_disabled" {
				return errors.New("Socket Mode is off in the Slack app")
			}
			return nil
		}
		select {
		case slots <- struct{}{}:
		default:
			// A wait for a free place could end after Slack told the person
			// that the press failed. So this one is not handled: a window
			// says that, and Slack shows a warning at a button.
			s.log.Warn("too many presses at the same time")
			if answer := busy(env); answer != nil {
				reply(rctx, env.ID, answer)
			}
			continue
		}
		work.Add(1)
		goroutines.Go("inbox-slack-press", func() {
			defer func() { <-slots; work.Done() }()
			// A press goes on when the connection closes.
			hctx, hcancel := context.WithTimeout(context.WithoutCancel(ctx), decideTimeout+2*callTimeout)
			defer hcancel()
			s.handle(hctx, c, env.Type, env.Payload, received, func(answer map[string]any) { reply(hctx, env.ID, answer) })
		})
	}
}

// busy is the answer to an envelope that finds every place taken: a notice
// over a submitted window, which keeps its fields, and none for the rest.
// It does not say that nothing is recorded: Slack can deliver a submission
// twice, and the first one can be in progress.
func busy(env envelope) map[string]any {
	var in interaction
	if env.Type != "interactive" || json.Unmarshal(env.Payload, &in) != nil || in.Type != "view_submission" {
		return nil
	}
	return respondView("push", notice("Toolyard is busy", "Close this notice and submit once more in a minute. The same decision never counts twice.", ""))
}

var errAppChanged = errors.New("the Slack app changed")

// keepAlive ends the connection when Slack stops answering, and when an
// admin changes the app or turns the channel off.
func (s *Service) keepAlive(ctx context.Context, conn *websocket.Conn, c *config, cancel context.CancelCauseFunc) {
	watch, ping := time.NewTicker(watchEvery), time.NewTicker(pingEvery)
	defer watch.Stop()
	defer ping.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-watch.C:
			if s.still(c) != nil {
				cancel(errAppChanged)
				return
			}
		case <-ping.C:
			pctx, done := context.WithTimeout(ctx, pingTimeout)
			err := conn.Ping(pctx)
			done()
			if err != nil && ctx.Err() == nil {
				cancel(fmt.Errorf("slack socket: no answer to a ping: %w", err))
				return
			}
		}
	}
}
