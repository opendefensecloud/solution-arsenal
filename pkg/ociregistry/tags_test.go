// Copyright BWI GmbH and Solution Arsenal contributors
// SPDX-License-Identifier: Apache-2.0

package ociregistry_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/registry"

	"go.opendefense.cloud/solar/pkg/ociregistry"
)

func TestListTags_ReturnsTagsAsSpelled(t *testing.T) {
	srv := httptest.NewServer(registry.New())
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	// Tags with a "v" are not strict semver; they must not be dropped.
	pushRandom(t, host, "ns/bootstrap-a", "v0.0.2")
	pushRandom(t, host, "ns/bootstrap-a", "v0.0.10")

	tags, err := ociregistry.ListTags(context.Background(), host+"/ns/bootstrap-a", authn.Anonymous, true)
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(tags)
	if !slices.Equal(tags, []string{"v0.0.10", "v0.0.2"}) {
		t.Fatalf("unexpected tags %v", tags)
	}
}

func TestListTags_UnknownRepositoryHasNoTags(t *testing.T) {
	srv := httptest.NewServer(registry.New())
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")

	tags, err := ociregistry.ListTags(context.Background(), host+"/ns/never-pushed", authn.Anonymous, true)
	if err != nil || len(tags) != 0 {
		t.Fatalf("expected no tags and no error, got %v, %v", tags, err)
	}
}

func TestListTags_ServerErrorIsAnError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")

	if tags, err := ociregistry.ListTags(context.Background(), host+"/ns/x", authn.Anonymous, true); err == nil {
		t.Fatalf("expected an error, got tags %v", tags)
	}
}

func TestListTags_NotFoundOutsideTheTagListIsAnError(t *testing.T) {
	// Something that answers 404 to everything is not a registry without the
	// repository: its tags could not be read.
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")

	if tags, err := ociregistry.ListTags(context.Background(), host+"/ns/x", authn.Anonymous, true); err == nil {
		t.Fatalf("expected an error, got tags %v", tags)
	}
}

func TestListTags_NotFoundOnALaterPageIsAnError(t *testing.T) {
	// The first page was read, so the repository exists: a 404 on the next page
	// leaves the list incomplete, it does not make it empty.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v2/":
			w.WriteHeader(http.StatusOK)
		case r.URL.Query().Has("last"):
			w.WriteHeader(http.StatusNotFound)
		default:
			w.Header().Set("Link", `</v2/ns/x/tags/list?last=v0.0.7>; rel="next"`)
			_, _ = w.Write([]byte(`{"name":"ns/x","tags":["v0.0.7"]}`))
		}
	}))
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")

	if tags, err := ociregistry.ListTags(context.Background(), host+"/ns/x", authn.Anonymous, true); err == nil {
		t.Fatalf("expected an error, got tags %v", tags)
	}
}
