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
// controller reads it: the tags of a bootstrap repository and whether a
// bootstrap chart is there. Nothing is pushed in these tests, so a repository
// has the tags a test gives it, and every chart is there unless marked missing.
type stubBootstrapRegistry struct {
	mu        sync.Mutex
	tags      map[string][]string // by repository, relative to the registry
	missing   map[string]bool     // by "repository:tag"
	listErr   error
	lookupErr error
}

func (s *stubBootstrapRegistry) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tags = map[string][]string{}
	s.missing = map[string]bool{}
	s.listErr = nil
	s.lookupErr = nil
}

// setTags sets the tags of repository ("<namespace>/bootstrap-<target>").
func (s *stubBootstrapRegistry) setTags(repository string, tags ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tags[repository] = tags
}

// setMissing marks the chart "repository:tag" as not in the registry, or as there again.
func (s *stubBootstrapRegistry) setMissing(ref string, missing bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.missing[ref] = missing
}

// failListWith makes ListTags return err until reset or failListWith(nil).
func (s *stubBootstrapRegistry) failListWith(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.listErr = err
}

// failLookupWith makes ManifestExists return err until reset or failLookupWith(nil).
func (s *stubBootstrapRegistry) failLookupWith(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lookupErr = err
}

// relative strips the registry host from a reference.
func relative(rawRef string) string {
	_, rest, _ := strings.Cut(rawRef, "/")

	return rest
}

func (s *stubBootstrapRegistry) ListTags(_ context.Context, rawRepo string, _ authn.Authenticator, _ bool) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.listErr != nil {
		return nil, s.listErr
	}

	return s.tags[relative(rawRepo)], nil
}

func (s *stubBootstrapRegistry) ManifestExists(_ context.Context, rawRef string, _ authn.Authenticator, _ bool) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.lookupErr != nil {
		return false, s.lookupErr
	}

	return !s.missing[relative(rawRef)], nil
}
