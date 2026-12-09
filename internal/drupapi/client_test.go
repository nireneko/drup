package drupapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestPublicWorksWithoutAPIKey(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Header.Get(HeaderAPIKey) != "" {
			t.Fatalf("expected no %s header on public tier", HeaderAPIKey)
		}
		_ = json.NewEncoder(w).Encode(VersionsResponse{
			Core: "11",
			Modules: []ModuleVersionResult{
				{MachineName: "pathauto", Status: "releases_found", Found: true},
			},
		})
	}))
	defer srv.Close()

	client := NewClient(srv.URL, "", srv.Client())
	resp, err := client.GetVersions(context.Background(), "11", []string{"pathauto"})
	if err != nil || len(resp.Modules) != 1 || hits.Load() != 1 {
		t.Fatalf("expected public tier success without key, got resp=%+v err=%v hits=%d", resp, err, hits.Load())
	}
}

func TestPublicFailureWithoutAPIKeyReturnsErrNoAPIKey(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	client := NewClient(srv.URL, "", srv.Client())
	if _, err := client.GetVersions(context.Background(), "11", []string{"pathauto"}); !errors.Is(err, ErrNoAPIKey) {
		t.Fatalf("expected ErrNoAPIKey after public failure without key, got %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("expected exactly 1 public attempt (no auth retry without key), got %d", hits.Load())
	}
}

func TestAuthFallbackTriesPublicThenAuthenticatedBaseURL(t *testing.T) {
	var seenHeaders []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get(HeaderAPIKey)
		seenHeaders = append(seenHeaders, key)
		if key == "" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"missing key"}`))
			return
		}
		if key != "secret-123" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("ETag", `"v1"`)
		_ = json.NewEncoder(w).Encode(VersionsResponse{
			Core: "11",
			Modules: []ModuleVersionResult{
				{MachineName: "pathauto", Status: "releases_found", Found: true},
			},
		})
	}))
	defer srv.Close()

	client := NewClient(srv.URL, "secret-123", srv.Client())
	resp, err := client.GetVersions(context.Background(), "11", []string{"pathauto"})
	if err != nil {
		t.Fatalf("GetVersions failed: %v", err)
	}
	if len(resp.Modules) != 1 || resp.Modules[0].MachineName != "pathauto" {
		t.Fatalf("unexpected response: %+v", resp)
	}
	if len(seenHeaders) != 2 || seenHeaders[0] != "" || seenHeaders[1] != "secret-123" {
		t.Fatalf("expected [\"\", \"secret-123\"], got %#v", seenHeaders)
	}

	// Second call sends If-None-Match and handles 304 Not Modified.
	srv304 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-None-Match") != `"v1"` {
			t.Fatalf("expected If-None-Match \"v1\", got %q", r.Header.Get("If-None-Match"))
		}
		w.WriteHeader(http.StatusNotModified)
	}))
	defer srv304.Close()

	client.publicBaseURL = srv304.URL
	client.authBaseURL = srv304.URL
	cachedResp, err := client.GetVersions(context.Background(), "11", []string{"pathauto"})
	if err != nil {
		t.Fatalf("GetVersions 304 failed: %v", err)
	}
	if len(cachedResp.Modules) != 1 || cachedResp.Modules[0].MachineName != "pathauto" {
		t.Fatalf("unexpected cached response: %+v", cachedResp)
	}
}

func TestGetVersionsChunksOverTwentyModules(t *testing.T) {
	var batches []int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mods := r.URL.Query().Get("modules")
		count := 1
		for _, ch := range mods {
			if ch == ',' {
				count++
			}
		}
		batches = append(batches, count)
		_ = json.NewEncoder(w).Encode(VersionsResponse{
			Core:    "11",
			Modules: make([]ModuleVersionResult, count),
		})
	}))
	defer srv.Close()

	modules := make([]string, 25)
	for i := range modules {
		modules[i] = "mod"
	}
	client := NewClient(srv.URL, "key", srv.Client())
	resp, err := client.GetVersions(context.Background(), "11", modules)
	if err != nil {
		t.Fatalf("GetVersions batch failed: %v", err)
	}
	if len(resp.Modules) != 25 {
		t.Fatalf("expected 25 modules, got %d", len(resp.Modules))
	}
	if len(batches) != 2 || batches[0] != 20 || batches[1] != 5 {
		t.Fatalf("expected batches [20 5], got %#v", batches)
	}
}

func TestUpgradesGetAndPost(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			_ = json.NewEncoder(w).Encode(UpgradesResponse{
				MachineName:      "commerce",
				QueriedVersion:   "2.2.1",
				FromVersionMinor: "2.2",
				Total:            1,
				Upgrades: []UpgradeRecord{
					{ID: 1, MachineName: "commerce", FromVersionExact: "2.2.1", ToVersion: "3.2.1", FromCore: 10, ToCore: 11, Status: "success"},
				},
			})
		case http.MethodPost:
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(UpgradeRecord{
				ID:               2,
				MachineName:      "commerce",
				FromVersionMinor: "2.2",
				FromVersionExact: "2.2.1",
				ToVersion:        "3.2.1",
				FromCore:         10,
				ToCore:           11,
				Status:           "success",
			})
		}
	}))
	defer srv.Close()

	client := NewClient(srv.URL, "key", srv.Client())
	got, err := client.GetUpgrades(context.Background(), UpgradesQuery{Module: "commerce", FromVersion: "2.2.1"})
	if err != nil || got.Total != 1 {
		t.Fatalf("GetUpgrades failed: got=%+v err=%v", got, err)
	}
	posted, err := client.ReportUpgrade(context.Background(), CreateUpgradeRequest{
		MachineName: "commerce",
		FromVersion: "2.2.1",
		ToVersion:   "3.2.1",
		FromCore:    "10",
		ToCore:      "11",
		Status:      "success",
	})
	if err != nil || posted.ID != 2 {
		t.Fatalf("ReportUpgrade failed: posted=%+v err=%v", posted, err)
	}
}
