// Copyright BWI GmbH and Solution Arsenal contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"strings"
	"sync"

	"github.com/google/go-containerregistry/pkg/authn"
)

// stubBootstrapRegistry stands in for the render registry where the Target
// controller reads it: the tags of a bootstrap repository. Nothing is pushed
// in these tests, so a repository has the tags a test gives it.
type stubBootstrapRegistry struct {
	mu      sync.Mutex
	tags    map[string][]string // by repository, relative to the registry
	listErr error
}

func (s *stubBootstrapRegistry) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tags = map[string][]string{}
	s.listErr = nil
}

// setTags sets the tags of repository ("<namespace>/bootstrap-<target>").
func (s *stubBootstrapRegistry) setTags(repository string, tags ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tags[repository] = tags
}

// failListWith makes ListTags return err until reset or failListWith(nil).
func (s *stubBootstrapRegistry) failListWith(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.listErr = err
}

func (s *stubBootstrapRegistry) ListTags(_ context.Context, rawRepo string, _ authn.Authenticator, _ bool) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.listErr != nil {
		return nil, s.listErr
	}

	// The repository without the registry host.
	_, repository, _ := strings.Cut(rawRepo, "/")

	return s.tags[repository], nil
}
