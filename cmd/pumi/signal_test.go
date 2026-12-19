package main

import (
	"io"
	"log/slog"
	"os"
	"syscall"
	"testing"
	"time"
)

func isClosed(c <-chan struct{}) bool {
	select {
	case <-c:
		return true
	case <-time.After(time.Second):
		return false
	}
}

func isOpen(c <-chan struct{}) bool {
	select {
	case <-c:
		return false
	case <-time.After(20 * time.Millisecond):
		return true
	}
}

func TestSignals(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	for name, tc := range map[string]struct {
		first, second os.Signal
	}{
		"SIGTERM twice":         {syscall.SIGTERM, syscall.SIGTERM},
		"SIGINT while draining": {syscall.SIGTERM, syscall.SIGINT},
	} {
		t.Run(name, func(t *testing.T) {
			sigs := make(chan os.Signal, 2)
			ctx, drain, stop := handleSignals(sigs, log)
			defer stop()
			sigs <- tc.first
			if !isClosed(drain) {
				t.Fatal("the first SIGTERM did not start the drain")
			}
			if !isOpen(ctx.Done()) {
				t.Fatal("the first SIGTERM stopped pumi at once")
			}
			sigs <- tc.second
			if !isClosed(ctx.Done()) {
				t.Fatal("the second signal did not stop pumi at once")
			}
		})
	}

	t.Run("SIGINT", func(t *testing.T) {
		sigs := make(chan os.Signal, 2)
		ctx, drain, stop := handleSignals(sigs, log)
		defer stop()
		sigs <- syscall.SIGINT
		if !isClosed(ctx.Done()) {
			t.Fatal("SIGINT did not stop pumi at once")
		}
		if !isOpen(drain) {
			t.Fatal("SIGINT started a drain")
		}
	})
}
