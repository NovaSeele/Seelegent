package signin

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/NovaSeele/Seelegent/internal/account"
	"github.com/NovaSeele/Seelegent/internal/api"
	"github.com/NovaSeele/Seelegent/internal/platform"
)

// endedWindow is a window that ended with the given result; it is its own opener.
type endedWindow struct {
	code int
	err  error
}

func (w endedWindow) Open(context.Context, platform.TerminalSpec) (Terminal, error) { return w, nil }
func (w endedWindow) Wait(context.Context) (int, error)                             { return w.code, w.err }
func (endedWindow) Identity() (pid int, start uint64, ok bool)                      { return 0, 0, false }

var errWindowClosed = errors.New("terminal: the window was closed before the command finished")

// The banner tells users to close the window when they are done, so a window that ended without success is not a
// failed sign-in yet: the account itself decides.
func TestWindowEndedWithoutSuccessChecksTheAccount(t *testing.T) {
	yes := func(context.Context, string) bool { return true }
	no := func(context.Context, string) bool { return false }
	for name, tc := range map[string]struct {
		window endedWindow
		check  func(context.Context, string) bool
		state  string
		msg    string
	}{
		"closed, signed in":     {endedWindow{-1, errWindowClosed}, yes, api.LoginDone, "Signed in."},
		"closed, signed out":    {endedWindow{-1, errWindowClosed}, no, api.LoginFailed, "closed before it finished"},
		"closed, no check":      {endedWindow{-1, errWindowClosed}, nil, api.LoginFailed, "closed before it finished"},
		"exit code, signed in":  {endedWindow{3, nil}, yes, api.LoginDone, "Signed in."},
		"exit code, signed out": {endedWindow{3, nil}, no, api.LoginFailed, "exit code 3"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, time.Hour)
			f.s.o.Opener, f.s.o.Check = tc.window, tc.check
			a := f.add(t, account.KindIsolated, false)
			if _, err := f.s.Start(t.Context(), a.ID); err != nil {
				t.Fatal(err)
			}
			if l := f.waitState(t, a.ID, tc.state); !strings.Contains(l.Message, tc.msg) {
				t.Errorf("message = %q, want %q", l.Message, tc.msg)
			}
			f.s.Close()
			f.mu.Lock()
			defer f.mu.Unlock()
			if len(f.done) != 1 || f.done[0] != (tc.state == api.LoginDone) {
				t.Errorf("OnDone = %v", f.done)
			}
			// The account may have been signed in all along: one the user turned off stays off.
			if got, err := f.accounts.Get(t.Context(), a.ID); err != nil || got.Enabled {
				t.Errorf("account = %+v, %v; want it still disabled", got, err)
			}
		})
	}
}

// slowWindow stays open until its context ends (the time limit, or a cancel).
type slowWindow struct{ endedWindow }

func (w slowWindow) Open(context.Context, platform.TerminalSpec) (Terminal, error) { return w, nil }
func (slowWindow) Wait(ctx context.Context) (int, error)                           { <-ctx.Done(); return -1, ctx.Err() }

func TestCancelledSignInIsNotChecked(t *testing.T) {
	f := newFixture(t, time.Hour)
	var checks atomic.Int32
	f.s.o.Opener = slowWindow{}
	f.s.o.Check = func(context.Context, string) bool { checks.Add(1); return true }
	a := f.add(t, account.KindIsolated, true)
	if _, err := f.s.Start(t.Context(), a.ID); err != nil {
		t.Fatal(err)
	}
	f.waitState(t, a.ID, api.LoginInTerminal)
	f.s.Close()
	f.mu.Lock()
	defer f.mu.Unlock()
	if n := checks.Load(); n != 0 || len(f.done) != 1 || f.done[0] {
		t.Errorf("checks = %d, OnDone = %v; want a cancelled sign-in", n, f.done)
	}
}

// A sign-in cancelled while its account is checked is cancelled, whatever the check says.
func TestCancelDuringCheck(t *testing.T) {
	f := newFixture(t, time.Hour)
	checking := make(chan struct{})
	f.s.o.Opener = endedWindow{-1, errWindowClosed}
	f.s.o.Check = func(ctx context.Context, _ string) bool { close(checking); <-ctx.Done(); return true }
	a := f.add(t, account.KindIsolated, true)
	if _, err := f.s.Start(t.Context(), a.ID); err != nil {
		t.Fatal(err)
	}
	<-checking
	f.s.Close()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.done) != 1 || f.done[0] || f.states[len(f.states)-1] != api.LoginFailed {
		t.Errorf("states = %v, OnDone = %v; want a cancelled sign-in", f.states, f.done)
	}
}

func TestSuccessfulExitCodeIsNotChecked(t *testing.T) {
	f := newFixture(t, time.Hour)
	var checks atomic.Int32
	f.s.o.Opener = endedWindow{}
	f.s.o.Check = func(context.Context, string) bool { checks.Add(1); return false }
	a := f.add(t, account.KindIsolated, false)
	if _, err := f.s.Start(t.Context(), a.ID); err != nil {
		t.Fatal(err)
	}
	f.waitState(t, a.ID, api.LoginDone)
	if got, err := f.accounts.Get(t.Context(), a.ID); err != nil || !got.Enabled || checks.Load() != 0 {
		t.Errorf("account = %+v, %v, checks = %d; want it enabled without a check", got, err, checks.Load())
	}
}
