package pool

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/actions/scaleset"

	"github.com/yagihash/pumi/internal/config"
)

type fakeDeleter struct {
	ss       *scaleset.RunnerScaleSet
	getErr   error
	runners  int
	known    bool
	countErr error
	deleted  []int

	held          bool
	releasedAfter int
}

func (f *fakeDeleter) GetRunnerScaleSet(_ context.Context, groupID int, name string) (*scaleset.RunnerScaleSet, error) {
	if groupID != defaultRunnerGroupID {
		return nil, errors.New("unexpected runner group")
	}
	if f.ss == nil || f.ss.Name != name {
		return nil, f.getErr
	}
	return f.ss, f.getErr
}

func (f *fakeDeleter) RegisteredRunners(context.Context, *scaleset.RunnerScaleSet) (int, bool, func(), error) {
	if f.countErr != nil {
		return 0, false, nil, f.countErr
	}
	f.held = true
	return f.runners, f.known, func() {
		if !f.held {
			panic("released twice")
		}
		f.held = false
		f.releasedAfter = len(f.deleted)
	}, nil
}

func (f *fakeDeleter) DeleteRunnerScaleSet(_ context.Context, id int) error {
	if !f.held {
		return errors.New("deleted without holding the scale set")
	}
	f.deleted = append(f.deleted, id)
	return nil
}

func TestDeleteRequestValidate(t *testing.T) {
	cfg := &config.Config{Targets: []config.Target{{Repository: "yagihash/pumi", ScaleSet: "tuna-test"}}}
	tests := []struct {
		name    string
		req     DeleteRequest
		wantErr bool
		inCfg   bool
	}{
		{name: "ok", req: DeleteRequest{Repository: "yagihash/rivus", ScaleSet: "tuna-test"}},
		{name: "other scale set of a target repository", req: DeleteRequest{Repository: "yagihash/pumi", ScaleSet: "old"}},
		{name: "target", req: DeleteRequest{Repository: "yagihash/pumi", ScaleSet: "tuna-test"}, wantErr: true, inCfg: true},
		{name: "target in other case", req: DeleteRequest{Repository: "Yagihash/Pumi", ScaleSet: "tuna-test"}, wantErr: true, inCfg: true},
		{name: "target with force", req: DeleteRequest{Repository: "yagihash/pumi", ScaleSet: "tuna-test", Force: true}, wantErr: true, inCfg: true},
		{name: "no repository", req: DeleteRequest{ScaleSet: "tuna-test"}, wantErr: true},
		{name: "repository not owner/name", req: DeleteRequest{Repository: "rivus", ScaleSet: "tuna-test"}, wantErr: true},
		{name: "repository as URL", req: DeleteRequest{Repository: "https://github.com/yagihash/rivus", ScaleSet: "tuna-test"}, wantErr: true},
		{name: "no scale set", req: DeleteRequest{Repository: "yagihash/rivus"}, wantErr: true},
		{name: "scale set upper case", req: DeleteRequest{Repository: "yagihash/rivus", ScaleSet: "Tuna"}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.req.Validate(cfg)
			if (err != nil) != tt.wantErr {
				t.Fatalf("Validate() = %v, want error %v", err, tt.wantErr)
			}
			if got := errors.Is(err, ErrScaleSetInConfig); got != tt.inCfg {
				t.Fatalf("errors.Is(%v, ErrScaleSetInConfig) = %v, want %v", err, got, tt.inCfg)
			}
		})
	}
}

func TestDeleteScaleSet(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	ss := &scaleset.RunnerScaleSet{ID: 7, Name: "tuna-test"}
	tests := []struct {
		name    string
		f       *fakeDeleter
		force   bool
		wantErr error
		deleted bool
	}{
		{name: "no runners", f: &fakeDeleter{ss: ss, known: true}, deleted: true},
		{name: "runners", f: &fakeDeleter{ss: ss, runners: 2, known: true}, wantErr: ErrRunnersRegistered},
		{name: "runners with force", f: &fakeDeleter{ss: ss, runners: 2, known: true}, force: true, deleted: true},
		{name: "unknown runners", f: &fakeDeleter{ss: ss}, wantErr: ErrRunnersUnknown},
		{name: "unknown runners with force", f: &fakeDeleter{ss: ss}, force: true, deleted: true},
		{name: "not found", f: &fakeDeleter{}, wantErr: ErrScaleSetNotFound},
		{name: "in use", f: &fakeDeleter{ss: ss, countErr: ErrScaleSetInUse}, force: true, wantErr: ErrScaleSetInUse},
		{name: "get fails", f: &fakeDeleter{ss: ss, getErr: scaleset.NotFoundError}, force: true, wantErr: scaleset.NotFoundError},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := DeleteRequest{Repository: "yagihash/rivus", ScaleSet: "tuna-test", Force: tt.force}
			_, err := DeleteScaleSet(context.Background(), tt.f, req, log)
			if tt.wantErr == nil && err != nil {
				t.Fatalf("DeleteScaleSet() = %v", err)
			}
			if tt.wantErr != nil && !errors.Is(err, tt.wantErr) {
				t.Fatalf("DeleteScaleSet() = %v, want %v", err, tt.wantErr)
			}
			if got := len(tt.f.deleted) > 0; got != tt.deleted {
				t.Fatalf("deleted = %v, want %v", tt.f.deleted, tt.deleted)
			}
			if tt.deleted && tt.f.deleted[0] != ss.ID {
				t.Fatalf("deleted %v, want [%d]", tt.f.deleted, ss.ID)
			}
			if tt.f.held {
				t.Fatal("the scale set was not released")
			}
			if tt.f.releasedAfter != len(tt.f.deleted) {
				t.Fatalf("released before the delete")
			}
		})
	}
}

func TestSessionGone(t *testing.T) {
	expired := errors.New("GitHub.Actions.Runtime.WebApi.RunnerScaleSetSessionExpiredException, GitHub.Actions.Runtime.WebApi: The session identifier 1 is not valid.")
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "expired after the delete", err: fmt.Errorf("%w: request DELETE failed: unexpected status code 400 Bad Request: %w", scaleset.BadRequestError, expired), want: true},
		{name: "not found", err: fmt.Errorf("%w: request DELETE failed", scaleset.NotFoundError), want: true},
		{name: "other bad request", err: fmt.Errorf("%w: request DELETE failed: InvalidRequestException", scaleset.BadRequestError)},
		{name: "expired without 400", err: fmt.Errorf("unexpected status code 500: %w", expired)},
		{name: "conflict", err: fmt.Errorf("%w: request DELETE failed", scaleset.ConflictError)},
		{name: "network", err: errors.New("connection refused")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := sessionGone(tt.err); got != tt.want {
				t.Fatalf("sessionGone(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}

// The scale set an earlier run left in an excluded repository is deleted, unless something listens on it.
func TestDeleteExcluded(t *testing.T) {
	ss := &scaleset.RunnerScaleSet{ID: 7, Name: "pumi-small"}
	for _, tc := range []struct {
		name    string
		d       *fakeDeleter
		deleted []int
		log     string
	}{
		{"none there", &fakeDeleter{}, nil, ""},
		{"left by an earlier run", &fakeDeleter{ss: ss, known: true}, []int{7}, `"msg":"deleted the scale set of an excluded repository","scale_set_id":7`},
		// An earlier run that was killed leaves the registrations of its runners.
		{"with runners registered", &fakeDeleter{ss: ss, runners: 2, known: true}, []int{7}, `"msg":"deleted the scale set of an excluded repository"`},
		{"runners unknown", &fakeDeleter{ss: ss}, []int{7}, `"msg":"deleted the scale set of an excluded repository"`},
		{"served by another process", &fakeDeleter{ss: ss, countErr: fmt.Errorf("%w; stop the process that listens on it first", ErrScaleSetInUse)}, nil,
			`"level":"WARN","msg":"cannot delete the scale set of an excluded repository","scale_set_id":7,"error":"the scale set has a listener`},
		{"lookup failed", &fakeDeleter{ss: ss, getErr: errors.New("boom")}, nil, `"level":"DEBUG","msg":"cannot look for the scale set of an excluded repository","error":"boom"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log, buf := jsonLog()
			deleteExcluded(t.Context(), tc.d, "pumi-small", log)
			if fmt.Sprint(tc.d.deleted) != fmt.Sprint(tc.deleted) {
				t.Fatalf("deleted %v, want %v", tc.d.deleted, tc.deleted)
			}
			if tc.d.held {
				t.Fatal("the scale set is still held")
			}
			if len(tc.deleted) > 0 && tc.d.releasedAfter != 1 {
				t.Fatal("the scale set was released before it was deleted")
			}
			if out := buf.String(); (tc.log == "") != (out == "") || !strings.Contains(out, tc.log) {
				t.Fatalf("log = %q, want it to hold %q", out, tc.log)
			}
		})
	}
}
