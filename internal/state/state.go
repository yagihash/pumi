package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

type Runner struct {
	Name       string    `json:"name"`
	Repository string    `json:"repository"`
	ScaleSet   string    `json:"scale_set"`
	RunnerID   int       `json:"runner_id"`
	CreatedAt  time.Time `json:"created_at,omitzero"`
}

type Store struct{ dir string }

var nameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)

func Open(dir string) (*Store, error) {
	d := filepath.Join(dir, "runners")
	if err := os.MkdirAll(d, 0o700); err != nil {
		return nil, err
	}
	return &Store{dir: d}, nil
}

func (s *Store) path(name string) (string, error) {
	if !nameRe.MatchString(name) {
		return "", fmt.Errorf("invalid runner name %q", name)
	}
	return filepath.Join(s.dir, name+".json"), nil
}

func (s *Store) Put(r Runner) error {
	p, err := s.path(r.Name)
	if err != nil {
		return err
	}
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(s.dir, ".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), p)
}

func (s *Store) Delete(name string) error {
	p, err := s.path(name)
	if err != nil {
		return err
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func (s *Store) List() ([]Runner, error) {
	ents, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, err
	}
	var out []Runner
	var errs []error
	for _, e := range ents {
		n := e.Name()
		if !e.Type().IsRegular() || strings.HasPrefix(n, ".") || !strings.HasSuffix(n, ".json") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(s.dir, n))
		if err != nil {
			errs = append(errs, err)
			continue
		}
		var r Runner
		if err := json.Unmarshal(b, &r); err != nil || r.Name+".json" != n {
			errs = append(errs, fmt.Errorf("state file %s is broken", n))
			continue
		}
		out = append(out, r)
	}
	return out, errors.Join(errs...)
}
