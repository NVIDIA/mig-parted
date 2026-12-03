/*
 * Copyright (c) 2025, NVIDIA CORPORATION.  All rights reserved.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package reconfigure

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

func TestNewDoesNotConnectSystemd(t *testing.T) {
	opts := &Options{
		NodeName:          "test-node",
		SelectedMigConfig: "all-disabled",
	}

	r, err := New(context.Background(), nil, []string{"nvidia-mig-parted"}, opts)
	if err != nil {
		t.Fatalf("New returned an unexpected error: %v", err)
	}
	if r == nil {
		t.Fatal("New returned a nil Reconfigure")
	}
	if r.systemdManager != nil {
		t.Error("New must not establish a systemd D-Bus connection; systemdManager should be nil")
	}
}

func TestSystemdMgrErrorIsNotCached(t *testing.T) {
	missing := "unix:path=" + filepath.Join(t.TempDir(), "does-not-exist")
	t.Setenv("DBUS_SYSTEM_BUS_ADDRESS", missing)
	t.Setenv("DBUS_LAUNCHD_SESSION_BUS_SOCKET", filepath.Join(t.TempDir(), "does-not-exist"))

	r := &Reconfigure{
		ctx:  context.Background(),
		opts: &Options{},
	}

	mgr, err := r.getSystemdManager()
	if err == nil {
		t.Fatal("expected an error when the systemd D-Bus socket is unavailable, got nil")
	}
	if mgr != nil {
		t.Errorf("expected a nil manager on error, got %v", mgr)
	}
	if r.systemdManager != nil {
		t.Error("a failed connection must not be cached; systemdManager should remain nil")
	}
}

func TestCleanupWithNilManager(t *testing.T) {
	r := &Reconfigure{}
	r.cleanup() // must not panic
}

func TestMaybeSetPaused(t *testing.T) {
	reconfigure := &Reconfigure{}

	tests := []struct {
		input    string
		expected string
	}{
		{"false", "false"},
		{"true", "paused-for-mig-change"},
		{"paused-for-mig-change", "paused-for-mig-change"},
		{"", "paused-for-mig-change"},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			result := reconfigure.maybeSetPaused(tt.input)
			if result != tt.expected {
				t.Errorf("maybeSetPaused(%s) = %s, want %s", tt.input, result, tt.expected)
			}
		})
	}
}

func TestMaybeSetTrue(t *testing.T) {
	reconfigure := &Reconfigure{}

	tests := []struct {
		input    string
		expected string
	}{
		{"false", "false"},
		{"true", "true"},
		{"paused-for-mig-change", "true"},
		{"", "true"},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			result := reconfigure.maybeSetTrue(tt.input)
			if result != tt.expected {
				t.Errorf("maybeSetTrue(%s) = %s, want %s", tt.input, result, tt.expected)
			}
		})
	}
}

func TestPublishMIGConfigState(t *testing.T) {
	for _, tc := range []struct {
		name             string
		state            string
		bootID           string
		failPatch        bool
		wantPublishError bool
	}{
		{name: "verified layout", state: migStateSuccess, bootID: "current-boot\n"},
		{name: "failed apply", state: migStateFailed},
		{name: "missing boot ID", state: migStateSuccess, wantPublishError: true},
		{name: "empty boot ID", state: migStateSuccess, bootID: "\n", wantPublishError: true},
		{name: "success patch rejected", state: migStateSuccess, bootID: "current-boot", failPatch: true, wantPublishError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			if tc.bootID != "" {
				dir := filepath.Join(root, "proc/sys/kernel/random")
				require.NoError(t, os.MkdirAll(dir, 0755))
				require.NoError(t, os.WriteFile(filepath.Join(dir, "boot_id"), []byte(tc.bootID), 0600))
			}
			var patches []map[string]map[string]string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				var patch struct{ Metadata map[string]map[string]string }
				if err := json.NewDecoder(req.Body).Decode(&patch); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				patches = append(patches, patch.Metadata)
				if tc.failPatch && patch.Metadata["labels"][migConfigStateLabel] == migStateSuccess {
					http.Error(w, "forbidden", http.StatusForbidden)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"kind":"Node","apiVersion":"v1"}`))
			}))
			defer server.Close()
			client, err := kubernetes.NewForConfig(&rest.Config{Host: server.URL})
			require.NoError(t, err)
			r, err := New(t.Context(), client, nil, &Options{NodeName: "worker", HostRootMount: root})
			require.NoError(t, err)
			err = r.setState(tc.state)
			if tc.wantPublishError {
				require.ErrorIs(t, err, ErrPublishSuccess)
			} else {
				require.NoError(t, err)
			}
			// Client deploy labels can be restored first. The state and boot ID must be published together.
			if tc.wantPublishError && !tc.failPatch {
				require.Len(t, patches, 1)
				require.NotContains(t, patches[0]["labels"], migConfigStateLabel)
				return
			}
			require.Len(t, patches, 2)
			want := map[string]map[string]string{"labels": {migConfigStateLabel: tc.state}}
			if tc.state == migStateSuccess {
				want["annotations"] = map[string]string{migManagerBootAnnotation: "current-boot"}
			}
			require.Equal(t, want, patches[1])
		})
	}
}
