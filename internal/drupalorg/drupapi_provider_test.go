package drupalorg

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/nireneko/drup/internal/drupapi"
)

func TestDrupAPIPrimaryAndFallbackToDrupalOrg(t *testing.T) {
	var drupAPIHits atomic.Int32
	var forcePublicFail atomic.Bool
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		drupAPIHits.Add(1)
		if forcePublicFail.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		switch r.URL.Path {
		case "/api/v1/drupal-modules/versions":
			compat := "^10.3 || ^11"
			date := "2026-10-01T12:00:00.000Z"
			_ = json.NewEncoder(w).Encode(drupapi.VersionsResponse{
				Core: "11",
				Modules: []drupapi.ModuleVersionResult{
					{
						MachineName:       "pathauto",
						Status:            "releases_found",
						Found:             true,
						MaintenanceStatus: "Actively maintained",
						Releases: []drupapi.Release{
							{
								Version:           "8.x-1.13",
								CoreCompatibility: &compat,
								ReleaseDate:       &date,
								SecurityCovered:   true,
								ReleaseTypes:      []string{"Bug fixes"},
							},
						},
					},
				},
			})
		case "/api/v1/drupal-modules/upgrades":
			if r.Method == http.MethodGet {
				_ = json.NewEncoder(w).Encode(drupapi.UpgradesResponse{
					MachineName:      "pathauto",
					QueriedVersion:   "8.x-1.12",
					FromVersionMinor: "8.1",
					Total:            1,
				})
				return
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(drupapi.UpgradeRecord{ID: 7, MachineName: "pathauto", Status: "success"})
		}
	}))
	defer apiSrv.Close()

	var doHits atomic.Int32
	doSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		doHits.Add(1)
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="utf-8"?>
<project>
  <short_name>pathauto</short_name>
  <project_status>published</project_status>
  <releases>
    <release>
      <version>8.x-1.13</version>
      <status>published</status>
      <core_compatibility>^10 || ^11</core_compatibility>
      <date>1700000000</date>
    </release>
  </releases>
</project>`))
	}))
	defer doSrv.Close()

	origReleaseBaseURL := releaseBaseURL
	origReleaseHistoryURL := releaseHistoryVersionURL
	releaseBaseURL = doSrv.URL + "/release-history/%s/current"
	releaseHistoryVersionURL = doSrv.URL + "/release-history/%s/%s"
	defer func() {
		releaseBaseURL = origReleaseBaseURL
		releaseHistoryVersionURL = origReleaseHistoryURL
	}()

	// 1. With API key configured, drup-api serves ModuleReleaseInfo, CheckRelease, UpgradePath.
	cleanup := SetDrupAPIClientForTest(func() (*drupapi.Client, error) {
		return drupapi.NewClient(apiSrv.URL, "test-key", apiSrv.Client()), nil
	})
	res, err := ModuleReleaseInfo("pathauto", "11")
	if err != nil || !res.Found || res.Status != "releases_found" || len(res.Releases) != 1 {
		t.Fatalf("ModuleReleaseInfo via drup-api failed: res=%+v err=%v", res, err)
	}
	check, err := CheckRelease("pathauto")
	if err != nil || !check.HasD11 || check.Latest != "8.x-1.13" {
		t.Fatalf("CheckRelease via drup-api failed: check=%+v err=%v", check, err)
	}
	rec, err := UpgradePath("pathauto", "10", "11")
	if err != nil || rec.Recommended == nil || rec.Recommended.Version != "8.x-1.13" {
		t.Fatalf("UpgradePath via drup-api failed: rec=%+v err=%v", rec, err)
	}
	hist, err := GetUpgradeHistory("pathauto", "8.x-1.12", "10", "11", 10)
	if err != nil || hist.Total != 1 {
		t.Fatalf("GetUpgradeHistory failed: hist=%+v err=%v", hist, err)
	}
	posted, err := ReportModuleUpgrade(drupapi.CreateUpgradeRequest{
		MachineName: "pathauto",
		FromVersion: "8.x-1.12",
		ToVersion:   "8.x-1.13",
		FromCore:    "10",
		ToCore:      "11",
		Status:      "success",
	})
	if err != nil || posted.ID != 7 {
		t.Fatalf("ReportModuleUpgrade failed: posted=%+v err=%v", posted, err)
	}
	if doHits.Load() != 0 {
		t.Fatalf("expected 0 fallback hits to drupal.org, got %d", doHits.Load())
	}
	cleanup()

	// 2. When public drup-api fails and no API key is configured, skips auth retry and falls back to updates.drupal.org.
	forcePublicFail.Store(true)
	beforeAPIHits := drupAPIHits.Load()
	cleanupNoKey := SetDrupAPIClientForTest(func() (*drupapi.Client, error) {
		return drupapi.NewClient(apiSrv.URL, "", apiSrv.Client()), nil
	})
	defer cleanupNoKey()

	batch, err := BatchModuleReleaseInfo("11", []string{"pathauto"})
	if err != nil || batch["pathauto"] == nil || !batch["pathauto"].Found {
		t.Fatalf("BatchModuleReleaseInfo fallback failed: batch=%+v err=%v", batch, err)
	}
	if drupAPIHits.Load()-beforeAPIHits != 1 {
		t.Fatalf("expected exactly 1 public drup-api attempt (no auth retry without key), got %d", drupAPIHits.Load()-beforeAPIHits)
	}
	if doHits.Load() == 0 {
		t.Fatal("expected fallback call to updates.drupal.org")
	}
}
