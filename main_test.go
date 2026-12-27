package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// newUpstream starts a fake GitHub API. Every request is recorded through the
// handler; the handler decides the response based on whether an Authorization
// header was sent.
func newUpstream(t *testing.T, h func(w http.ResponseWriter, r *http.Request)) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(h))
	t.Cleanup(srv.Close)
	return srv
}

// resetGitHub resets the package-level GitHub state tests touch.
func resetGitHub(t *testing.T, base, token string) {
	t.Helper()
	oldBase, oldToken, oldRepo := apiBase, githubToken, repo
	t.Cleanup(func() {
		apiBase, githubToken, repo = oldBase, oldToken, oldRepo
	})
	apiBase = base
	githubToken = token
	repo = defaultRepo
	githubRefusedAt.Store(0)
	memCacheMu.Lock()
	memCache = make(map[string]*memEntry)
	memCacheMu.Unlock()
}

func healthz(t *testing.T) (int, map[string]any) {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	handleHealthz(rec, req)
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("/healthz body is not JSON: %v (%q)", err, rec.Body.String())
	}
	return rec.Code, body
}

// A refused token (401) is reported in one field, /healthz stays 200, and the
// same proxy request is retried without the token so a public repo still works.
func TestRefusedTokenFallsBackToUnauthenticated(t *testing.T) {
	var withToken, withoutToken atomic.Int32
	srv := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			withToken.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"message":"Bad credentials"}`))
			return
		}
		withoutToken.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{"number":7}]`))
	})
	resetGitHub(t, srv.URL, "refused-token")

	rec := httptest.NewRecorder()
	handleGitHubProxy(rec, httptest.NewRequest(http.MethodGet, "/api/github/pulls?state=open", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("proxy status = %d, want 200; body=%q", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"number":7`) {
		t.Fatalf("proxy body = %q, want the public repo payload", rec.Body.String())
	}
	if withToken.Load() != 1 || withoutToken.Load() != 1 {
		t.Fatalf("upstream calls with token=%d without=%d, want 1 and 1", withToken.Load(), withoutToken.Load())
	}

	code, body := healthz(t)
	if code != http.StatusOK {
		t.Fatalf("/healthz status = %d, want 200", code)
	}
	if body["status"] != "ok" {
		t.Fatalf("/healthz status field = %v, want ok", body["status"])
	}
	if body["github"] != "unauthorized" {
		t.Fatalf("/healthz github field = %v, want unauthorized", body["github"])
	}

	// Once refused, later requests go straight out without the token.
	rec = httptest.NewRecorder()
	handleGitHubProxy(rec, httptest.NewRequest(http.MethodGet, "/api/github/issues?state=open", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("second proxy status = %d, want 200", rec.Code)
	}
	if withToken.Load() != 1 {
		t.Fatalf("token sent again after refusal: with token = %d, want 1", withToken.Load())
	}
}

// A 401 without any configured token is not "unauthorized": there is no token
// to refuse.
func TestHealthzReportsOKWithoutToken(t *testing.T) {
	srv := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	})
	resetGitHub(t, srv.URL, "")

	code, body := healthz(t)
	if code != http.StatusOK || body["github"] != "ok" {
		t.Fatalf("/healthz = %d github=%v, want 200 ok", code, body["github"])
	}

	rec := httptest.NewRecorder()
	handleGitHubProxy(rec, httptest.NewRequest(http.MethodGet, "/api/github/pulls", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("proxy status = %d, want 401 passed through", rec.Code)
	}
	if _, body := healthz(t); body["github"] != "ok" {
		t.Fatalf("/healthz github = %v after untokened 401, want ok", body["github"])
	}
}

// A working token reports "ok".
func TestHealthzReportsOKWithWorkingToken(t *testing.T) {
	srv := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer good-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`[]`))
	})
	resetGitHub(t, srv.URL, "good-token")

	rec := httptest.NewRecorder()
	handleGitHubProxy(rec, httptest.NewRequest(http.MethodGet, "/api/github/pulls", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("proxy status = %d, want 200", rec.Code)
	}
	if code, body := healthz(t); code != http.StatusOK || body["github"] != "ok" {
		t.Fatalf("/healthz = %d github=%v, want 200 ok", code, body["github"])
	}
}

// While the token is marked unauthorized, requests do not carry it, so a
// public repo keeps being served without the token.
func TestUnauthorizedStateKeepsServingWithoutToken(t *testing.T) {
	var authed atomic.Int32
	srv := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			authed.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`[]`))
	})
	resetGitHub(t, srv.URL, "bad-token")
	githubRefusedAt.Store(time.Now().UnixNano())

	rec := httptest.NewRecorder()
	handleGitHubProxy(rec, httptest.NewRequest(http.MethodGet, "/api/github/pulls", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("proxy status = %d, want 200", rec.Code)
	}
	if authed.Load() != 0 {
		t.Fatalf("token sent while unauthorized: authed calls = %d, want 0", authed.Load())
	}
	if _, body := healthz(t); body["github"] != "unauthorized" {
		t.Fatalf("/healthz github = %v, want unauthorized", body["github"])
	}
}

// The conditional If-None-Match header survives the 401 retry.
func TestDoGitHubRetainsETagOnRetry(t *testing.T) {
	var seenETag, seenAuth string
	var calls int
	srv := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			if r.Header.Get("Authorization") == "" {
				t.Errorf("first call has no token")
			}
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		seenETag = r.Header.Get("If-None-Match")
		seenAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusNotModified)
	})
	resetGitHub(t, srv.URL, "bad-token")

	resp, err := doGitHubWithETag(context.Background(), srv.URL+"/x", "test", `"etag-1"`)
	if err != nil {
		t.Fatalf("doGitHubWithETag: %v", err)
	}
	resp.Body.Close()
	if calls != 2 {
		t.Fatalf("calls = %d, want 2", calls)
	}
	if seenETag != `"etag-1"` {
		t.Fatalf("retry If-None-Match = %q, want %q", seenETag, `"etag-1"`)
	}
	if seenAuth != "" {
		t.Fatalf("retry carried Authorization %q, want none", seenAuth)
	}
}

// /api/pipeline/summary uses the same fallback and still returns 200.
func TestPipelineSummaryFallsBackOnRefusedToken(t *testing.T) {
	srv := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch {
		case strings.Contains(r.URL.Path, "/issues"):
			_, _ = w.Write([]byte(`[{"number":1}]`))
		case strings.Contains(r.URL.Path, "/pulls"):
			_, _ = w.Write([]byte(`[]`))
		default:
			_, _ = w.Write([]byte(`{"workflow_runs":[]}`))
		}
	})
	resetGitHub(t, srv.URL, "bad-token")

	rec := httptest.NewRecorder()
	handlePipelineSummary(rec, httptest.NewRequest(http.MethodGet, "/api/pipeline/summary", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("summary status = %d, want 200", rec.Code)
	}
	var sum map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &sum); err != nil {
		t.Fatalf("summary not JSON: %v", err)
	}
	if _, body := healthz(t); body["github"] != "unauthorized" {
		t.Fatalf("/healthz github = %v, want unauthorized", body["github"])
	}
}

// repo discovery uses the fallback too.
func TestDiscoverReposFallsBackOnRefusedToken(t *testing.T) {
	srv := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`[{"full_name":"org/public-repo","name":"public-repo"}]`))
	})
	resetGitHub(t, srv.URL, "bad-token")
	oldOrg := org
	org = "org"
	t.Cleanup(func() { org = oldOrg })
	oldRepos := discoveredRepos
	oldSet := discoveredRepoSet
	t.Cleanup(func() { discoveredRepos, discoveredRepoSet = oldRepos, oldSet })

	discoverRepos("org")
	if !isDiscoveredRepo("org/public-repo") {
		t.Fatalf("public repo not discovered via fallback")
	}
	if _, body := healthz(t); body["github"] != "unauthorized" {
		t.Fatalf("/healthz github = %v, want unauthorized", body["github"])
	}
}

func TestResolveGitHubURLRejectsEncodedDots(t *testing.T) {
	for _, p := range []string{"/api/github/%2e%2e/%2e%2e/user", "/api/github/../user", "/api/github/pulls%2f.."} {
		if u, _, ok := resolveGitHubURL(p); ok {
			t.Errorf("%s accepted as %s", p, u)
		}
	}
	if _, _, ok := resolveGitHubURL("/api/github/pulls"); !ok {
		t.Error("a plain path was refused")
	}
}

func TestRefusedTokenIsTriedAgainLater(t *testing.T) {
	old := githubToken
	githubToken = "t"
	defer func() { githubToken = old; githubRefusedAt.Store(0) }()
	githubRefusedAt.Store(time.Now().UnixNano())
	if req, _ := newGitHubRequest(context.Background(), "http://x", "ua", ""); req.Header.Get("Authorization") != "" {
		t.Error("a token refused a moment ago was sent")
	}
	if githubHealth() != "unauthorized" {
		t.Error("health does not say the token was refused")
	}
	githubRefusedAt.Store(time.Now().Add(-tokenRetryAfter - time.Second).UnixNano())
	if req, _ := newGitHubRequest(context.Background(), "http://x", "ua", ""); req.Header.Get("Authorization") == "" {
		t.Error("the token is never tried again")
	}
}
