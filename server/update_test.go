package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Autumn-27/artex/selfupdate"
)

func TestReleaseCacheCachesThenForceRefreshes(t *testing.T) {
	var calls atomic.Int32
	c := &releaseCache{}
	c.fetch = func(context.Context, *http.Client) (*selfupdate.Release, error) {
		n := calls.Add(1)
		if n == 1 {
			return &selfupdate.Release{TagName: "v1.0.0"}, nil
		}
		return &selfupdate.Release{TagName: "v1.1.0"}, nil
	}

	rel, err := c.get(context.Background(), selfupdate.NewClient(""), false)
	if err != nil || rel.TagName != "v1.0.0" {
		t.Fatalf("first get: rel=%v err=%v", rel, err)
	}
	rel, err = c.get(context.Background(), selfupdate.NewClient(""), false)
	if err != nil || rel.TagName != "v1.0.0" {
		t.Fatalf("cached get: rel=%v err=%v", rel, err)
	}
	if calls.Load() != 1 {
		t.Fatalf("cached get fetched %d times, want 1", calls.Load())
	}
	rel, err = c.get(context.Background(), selfupdate.NewClient(""), true)
	if err != nil || rel.TagName != "v1.1.0" {
		t.Fatalf("forced get: rel=%v err=%v", rel, err)
	}
	if calls.Load() != 2 {
		t.Fatalf("forced get fetched %d times, want 2", calls.Load())
	}
}

func TestReleaseCacheDoesNotCacheCanceledRequest(t *testing.T) {
	var calls atomic.Int32
	c := &releaseCache{}
	c.fetch = func(ctx context.Context, _ *http.Client) (*selfupdate.Release, error) {
		calls.Add(1)
		if calls.Load() == 1 {
			return nil, ctx.Err()
		}
		return &selfupdate.Release{TagName: "v1.0.0"}, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.get(ctx, selfupdate.NewClient(""), false); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled get: err=%v, want context.Canceled", err)
	}
	rel, err := c.get(context.Background(), selfupdate.NewClient(""), false)
	if err != nil || rel.TagName != "v1.0.0" {
		t.Fatalf("after cancel: rel=%v err=%v", rel, err)
	}
	if calls.Load() != 2 {
		t.Fatalf("canceled result was cached; fetch calls=%d", calls.Load())
	}
}

func withUpdateTestRelease(t *testing.T, rel *selfupdate.Release, err error) {
	t.Helper()
	relCache.mu.Lock()
	oldFetch := relCache.fetch
	oldRel, oldErr, oldAt := relCache.rel, relCache.err, relCache.at
	relCache.fetch = func(context.Context, *http.Client) (*selfupdate.Release, error) { return rel, err }
	relCache.rel, relCache.err, relCache.at = nil, nil, time.Time{}
	relCache.mu.Unlock()
	t.Cleanup(func() {
		relCache.mu.Lock()
		relCache.fetch = oldFetch
		relCache.rel, relCache.err, relCache.at = oldRel, oldErr, oldAt
		relCache.mu.Unlock()
	})
}

func TestSelfUpdateCheckHandlers(t *testing.T) {
	oldVersion := BuildVersion
	t.Cleanup(func() { BuildVersion = oldVersion })
	s := &Server{m: &Manager{}}

	t.Run("dev build disabled", func(t *testing.T) {
		BuildVersion = "dev"
		withUpdateTestRelease(t, &selfupdate.Release{TagName: "v9.9.9"}, nil)
		rec := httptest.NewRecorder()
		s.selfUpdateCheck(rec, httptest.NewRequest(http.MethodGet, "/api/update/check", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		var out map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		if out["comparable"] != false || out["has_update"] != false {
			t.Fatalf("dev build must not be updatable: %v", out)
		}
		if reason, _ := out["reason"].(string); !strings.Contains(reason, "disabled") {
			t.Fatalf("missing disabled reason: %v", out["reason"])
		}
		if out["repo"] != selfupdate.Repo {
			t.Fatalf("repo=%v, want %s", out["repo"], selfupdate.Repo)
		}
	})

	t.Run("release build sees newer asset", func(t *testing.T) {
		BuildVersion = "0.1.0"
		asset := selfupdate.AssetName("v9.9.9", runtime.GOOS, runtime.GOARCH)
		withUpdateTestRelease(t, &selfupdate.Release{
			TagName: "v9.9.9",
			HTMLURL: "https://github.com/" + selfupdate.Repo + "/releases/tag/v9.9.9",
			Assets:  []selfupdate.Asset{{Name: asset, Size: 1234}},
		}, nil)
		rec := httptest.NewRecorder()
		s.selfUpdateCheck(rec, httptest.NewRequest(http.MethodGet, "/api/update/check?force=1", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		var out map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		if out["comparable"] != true || out["has_update"] != true {
			t.Fatalf("newer release not reported: %v", out)
		}
		if out["asset_available"] != true || out["asset"] != asset {
			t.Fatalf("asset not detected: %v", out)
		}
	})

	t.Run("github failure is reported not hidden", func(t *testing.T) {
		BuildVersion = "0.1.0"
		withUpdateTestRelease(t, nil, errors.New("rate limited"))
		rec := httptest.NewRecorder()
		s.selfUpdateCheck(rec, httptest.NewRequest(http.MethodGet, "/api/update/check", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		var out map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		if out["error"] != "rate limited" {
			t.Fatalf("error=%v", out["error"])
		}
	})
}
