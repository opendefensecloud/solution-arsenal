// Copyright BWI GmbH and Solution Arsenal contributors
// SPDX-License-Identifier: Apache-2.0

package ociregistry

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/google/go-containerregistry/pkg/authn"
	ociname "github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
)

// ListTags returns the tags of rawRepo ("host/path", without a tag), as the
// registry spells them. A repository the registry does not know has no tags;
// every other failure is an error, so that "could not look" is never taken for
// "nothing there".
func ListTags(ctx context.Context, rawRepo string, auth authn.Authenticator, insecure bool) ([]string, error) {
	parseOpts := []ociname.Option{}
	if insecure {
		parseOpts = append(parseOpts, ociname.Insecure)
	}

	repo, err := ociname.NewRepository(rawRepo, parseOpts...)
	if err != nil {
		return nil, fmt.Errorf("invalid OCI repository %q: %w", rawRepo, err)
	}

	opts := []remote.Option{remote.WithContext(ctx)}
	if auth != nil && auth != authn.Anonymous {
		opts = append(opts, remote.WithAuth(auth))
	}

	tags, err := remote.List(repo, opts...)
	if err != nil {
		var terr *transport.Error
		// Only the tag list itself saying 404 means "no such repository". A 404
		// from the version check or a token endpoint means the tags were not read.
		if errors.As(err, &terr) && terr.StatusCode == http.StatusNotFound &&
			terr.Request != nil && strings.HasSuffix(terr.Request.URL.Path, "/tags/list") {
			return nil, nil
		}

		return nil, fmt.Errorf("list tags of %s: %w", repo.String(), err)
	}

	return tags, nil
}
