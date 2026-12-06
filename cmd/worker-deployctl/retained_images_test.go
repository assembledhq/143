package main

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

type fakeRetainedImageLister struct {
	images []string
	err    error
	called bool
}

func (f *fakeRetainedImageLister) ListRetainedImages(context.Context) ([]string, error) {
	f.called = true
	return f.images, f.err
}

func TestRetainedImages(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		args     []string
		images   []string
		err      error
		called   bool
		jsonOut  bool
		expected string
		wantErr  bool
	}{
		{
			name:     "lists protected references",
			args:     []string{"--json"},
			images:   []string{"ghcr.io/assembledhq/143-server:aaaa", "ghcr.io/assembledhq/143-server@sha256:bbbb"},
			called:   true,
			jsonOut:  true,
			expected: `{"protected_images":["ghcr.io/assembledhq/143-server:aaaa","ghcr.io/assembledhq/143-server@sha256:bbbb"]}`,
		},
		{name: "empty retention encodes an empty list", args: []string{"--json"}, called: true, jsonOut: true, expected: `{"protected_images":[]}`},
		{name: "store failure is not an empty list", args: []string{"--json"}, err: errors.New("connection reset"), called: true, jsonOut: true, wantErr: true},
		{name: "unknown flag halts before reading", args: []string{"--all"}, wantErr: true},
		{name: "positional argument halts before reading", args: []string{"--json", "extra"}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			store := &fakeRetainedImageLister{images: tt.images, err: tt.err}
			output, jsonOut, err := retainedImages(context.Background(), store, tt.args)
			require.Equal(t, tt.called, store.called, "only valid invocations should read retention")
			if tt.wantErr {
				require.Error(t, err, "the collector must see a failure instead of an empty protection set")
				return
			}
			require.NoError(t, err, "a valid retention read should succeed")
			require.Equal(t, tt.jsonOut, jsonOut, "honor the machine-readable output flag")
			encoded, err := json.Marshal(output)
			require.NoError(t, err, "retention output should encode")
			require.JSONEq(t, tt.expected, string(encoded), "the shell collector parses this exact output contract")
		})
	}
}
