package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"testing"
	"time"
)

func useFastImageRetryBackoff(t *testing.T) {
	t.Helper()
	previous := imageRetryBackoff
	imageRetryBackoff = func(int) time.Duration { return time.Millisecond }
	t.Cleanup(func() {
		imageRetryBackoff = previous
	})
}

func TestLoadConfigDefaultsToGrokUpstream(t *testing.T) {
	t.Setenv("UPSTREAM_BASE_URL", "")
	t.Setenv("IMAGINATION_SPACE_LIMITED_FREE_DAILY_MAX", "")
	t.Setenv("IMAGINATION_SPACE_LIMITED_FREE_GROK_DAILY_MAX", "")

	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("loadConfig() error = %v", err)
	}
	if got := cfg.UpstreamBase.String(); got != "https://grok.tap365.org" {
		t.Fatalf("default upstream = %q, want %q", got, "https://grok.tap365.org")
	}
	if cfg.LimitedFreeDailyMax != 5 {
		t.Fatalf("default GPT daily max = %d, want 5", cfg.LimitedFreeDailyMax)
	}
	if cfg.LimitedFreeGrokDailyMax != 10 {
		t.Fatalf("default Grok daily max = %d, want 10", cfg.LimitedFreeGrokDailyMax)
	}
}

func TestLimitedFreeUsesIndependentGPTAndGrokDailyLimits(t *testing.T) {
	limiter := &freeUsageLimiter{
		records:      map[string]usageRecord{},
		dailyMax:     5,
		grokDailyMax: 10,
		daily4KMax:   5,
		salt:         "test-salt",
		storePath:    filepath.Join(t.TempDir(), "usage.json"),
		now:          func() time.Time { return time.Date(2026, 7, 10, 13, 0, 0, 0, time.Local) },
	}
	req := limitedFreeJSONRequest(t, `{}`)

	for i := 0; i < 5; i++ {
		if !limiter.Reserve(req, usageCost{Total: 1, Channel: "gpt"}).Allowed {
			t.Fatalf("GPT image %d should be allowed", i+1)
		}
	}
	if limiter.Reserve(req, usageCost{Total: 1, Channel: "gpt"}).Allowed {
		t.Fatal("GPT image 6 should be rejected")
	}

	for i := 0; i < 10; i++ {
		if !limiter.Reserve(req, usageCost{Total: 1, Channel: "grok"}).Allowed {
			t.Fatalf("Grok image %d should be allowed independently", i+1)
		}
	}
	if limiter.Reserve(req, usageCost{Total: 1, Channel: "grok"}).Allowed {
		t.Fatal("Grok image 11 should be rejected")
	}
}

func TestNewGrokImageModelsUseGrokQuotaChannel(t *testing.T) {
	for _, model := range []string{"grok-image", "grok-image-edit"} {
		if got := imageQuotaChannelFromModel(model); got != "grok" {
			t.Fatalf("model %q channel = %q, want grok", model, got)
		}
	}
}

func TestLimitedFreeGrokImageFallsBackToGPTWithRewrittenModel(t *testing.T) {
	useFastImageRetryBackoff(t)
	primaryHits := 0
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		primaryHits++
		if got := r.Header.Get("Authorization"); got != "Bearer grok-free-key" {
			t.Errorf("primary authorization = %q", got)
		}
		writeJSON(w, http.StatusBadGateway, map[string]any{
			"error": map[string]any{"message": "grok unavailable"},
		})
	}))
	defer primary.Close()
	primaryURL, _ := url.Parse(primary.URL)

	fallbackHits := 0
	fallback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fallbackHits++
		if got := r.Header.Get("Authorization"); got != "Bearer gpt-fallback-key" {
			t.Errorf("fallback authorization = %q", got)
		}
		if got := r.Header.Get("X-Imagination-Space-Fallback"); got != "gpt" {
			t.Errorf("fallback marker = %q", got)
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if got := body["model"]; got != "gpt-image-2" {
			t.Fatalf("fallback model = %v, want gpt-image-2", got)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{{"b64_json": "ZmFsbGJhY2stb2s="}},
		})
	}))
	defer fallback.Close()
	fallbackURL, _ := url.Parse(fallback.URL)

	handler := newProxyHandler(config{
		UpstreamBase:            primaryURL,
		LimitedFreeKey:          "grok-free-key",
		LimitedFreeDailyMax:     5,
		LimitedFreeGrokDailyMax: 10,
		LimitedFreeDaily4KMax:   5,
		GPTFallbackBase:         fallbackURL,
		GPTFallbackKey:          "gpt-fallback-key",
		GPTFallbackModel:        "gpt-image-2",
		RateLimitSalt:           "test-salt",
		RateLimitStorePath:      filepath.Join(t.TempDir(), "usage.json"),
	})

	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, limitedFreeJSONRequest(t, `{"model":"grok-image","n":1}`))
	if resp.Code != http.StatusOK {
		t.Fatalf("fallback response status=%d body=%s", resp.Code, resp.Body.String())
	}
	if primaryHits != 5 {
		t.Fatalf("primary attempts = %d, want 5", primaryHits)
	}
	if fallbackHits != 1 {
		t.Fatalf("fallback attempts = %d, want 1", fallbackHits)
	}
}

func TestLimitedFreeGrokFallbackConsumesGPTQuotaInsteadOfGrokQuota(t *testing.T) {
	useFastImageRetryBackoff(t)
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusBadGateway, map[string]any{
			"error": map[string]any{"message": "grok unavailable"},
		})
	}))
	defer primary.Close()
	primaryURL, _ := url.Parse(primary.URL)

	fallbackHits := 0
	fallback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fallbackHits++
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{{"b64_json": "ZmFsbGJhY2stb2s="}},
		})
	}))
	defer fallback.Close()
	fallbackURL, _ := url.Parse(fallback.URL)

	handler := newProxyHandler(config{
		UpstreamBase:            primaryURL,
		LimitedFreeKey:          "grok-free-key",
		LimitedFreeDailyMax:     1,
		LimitedFreeGrokDailyMax: 10,
		LimitedFreeDaily4KMax:   5,
		GPTFallbackBase:         fallbackURL,
		GPTFallbackKey:          "gpt-fallback-key",
		GPTFallbackModel:        "gpt-image-2",
		RateLimitSalt:           "test-salt",
		RateLimitStorePath:      filepath.Join(t.TempDir(), "usage.json"),
	})

	for attempt := 1; attempt <= 2; attempt++ {
		resp := httptest.NewRecorder()
		handler.ServeHTTP(resp, limitedFreeJSONRequest(t, `{"model":"grok-image","n":1}`))
		if attempt == 1 && resp.Code != http.StatusOK {
			t.Fatalf("first fallback response status=%d body=%s", resp.Code, resp.Body.String())
		}
		if attempt == 2 && resp.Code != http.StatusTooManyRequests {
			t.Fatalf("second fallback response status=%d body=%s, want 429", resp.Code, resp.Body.String())
		}
	}
	if fallbackHits != 1 {
		t.Fatalf("GPT quota exhaustion must stop before fallback generation, fallbackHits=%d", fallbackHits)
	}
}

func TestLimitedFreeGrokDoesNotFallbackOnUnauthorized(t *testing.T) {
	primaryHits := 0
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		primaryHits++
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": map[string]any{"message": "bad primary key"}})
	}))
	defer primary.Close()
	primaryURL, _ := url.Parse(primary.URL)

	fallback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("401 must not invoke GPT fallback")
	}))
	defer fallback.Close()
	fallbackURL, _ := url.Parse(fallback.URL)

	handler := newProxyHandler(config{
		UpstreamBase:            primaryURL,
		LimitedFreeKey:          "grok-free-key",
		LimitedFreeDailyMax:     5,
		LimitedFreeGrokDailyMax: 10,
		LimitedFreeDaily4KMax:   5,
		GPTFallbackBase:         fallbackURL,
		GPTFallbackKey:          "gpt-fallback-key",
		GPTFallbackModel:        "gpt-image-2",
		RateLimitSalt:           "test-salt",
		RateLimitStorePath:      filepath.Join(t.TempDir(), "usage.json"),
	})

	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, limitedFreeJSONRequest(t, `{"model":"grok-image","n":1}`))
	if resp.Code != http.StatusUnauthorized {
		t.Fatalf("401 response status=%d body=%s", resp.Code, resp.Body.String())
	}
	if primaryHits != 1 {
		t.Fatalf("primary hits=%d, want 1", primaryHits)
	}
}

func TestLimitedFreeImageRequestRetriesUpToFiveTimesOn502(t *testing.T) {
	useFastImageRetryBackoff(t)
	upstreamHits := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits++
		if upstreamHits < 5 {
			writeJSON(w, http.StatusBadGateway, map[string]any{
				"error": map[string]any{"message": "temporary upstream failure"},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{{"b64_json": "ok"}},
		})
	}))
	defer upstream.Close()
	upstreamURL, _ := url.Parse(upstream.URL)

	handler := newProxyHandler(config{
		UpstreamBase:          upstreamURL,
		LimitedFreeKey:        "test-free-key",
		LimitedFreeDailyMax:   10,
		LimitedFreeDaily4KMax: 5,
		RateLimitSalt:         "test-salt",
		RateLimitStorePath:    filepath.Join(t.TempDir(), "usage.json"),
	})

	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, limitedFreeJSONRequest(t, `{"n":1}`))
	if resp.Code != http.StatusOK {
		t.Fatalf("retry request status=%d body=%s", resp.Code, resp.Body.String())
	}
	if upstreamHits != 5 {
		t.Fatalf("expected 5 upstream attempts, got %d", upstreamHits)
	}
}

func TestLimitedFreeImageRequestRetriesUpToFiveTimesOnEmpty200Body(t *testing.T) {
	useFastImageRetryBackoff(t)
	upstreamHits := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits++
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		if upstreamHits < 5 {
			w.WriteHeader(http.StatusOK)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{{"b64_json": "ok"}},
		})
	}))
	defer upstream.Close()
	upstreamURL, _ := url.Parse(upstream.URL)

	handler := newProxyHandler(config{
		UpstreamBase:          upstreamURL,
		LimitedFreeKey:        "test-free-key",
		LimitedFreeDailyMax:   10,
		LimitedFreeDaily4KMax: 5,
		RateLimitSalt:         "test-salt",
		RateLimitStorePath:    filepath.Join(t.TempDir(), "usage.json"),
	})

	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, limitedFreeJSONRequest(t, `{"n":1}`))
	if resp.Code != http.StatusOK {
		t.Fatalf("retry empty 200 status=%d body=%s", resp.Code, resp.Body.String())
	}
	if upstreamHits != 5 {
		t.Fatalf("expected 5 upstream attempts on empty 200 body, got %d", upstreamHits)
	}
}

func TestLimitedFreeFallbackKeyUsedWhenPrimaryAuthFails(t *testing.T) {
	useFastImageRetryBackoff(t)
	var authHeaders []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeaders = append(authHeaders, r.Header.Get("Authorization"))
		if r.Header.Get("Authorization") == "Bearer primary-key" {
			writeJSON(w, http.StatusUnauthorized, map[string]any{
				"error": map[string]any{"message": "primary disabled", "code": "API_KEY_DISABLED"},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{{"b64_json": "ok"}},
		})
	}))
	defer upstream.Close()
	upstreamURL, _ := url.Parse(upstream.URL)

	handler := newProxyHandler(config{
		UpstreamBase:          upstreamURL,
		LimitedFreeKeys:       []string{"primary-key", "fallback-key"},
		LimitedFreeDailyMax:   10,
		LimitedFreeDaily4KMax: 5,
		RateLimitSalt:         "test-salt",
		RateLimitStorePath:    filepath.Join(t.TempDir(), "usage.json"),
	})

	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, limitedFreeJSONRequest(t, `{"n":1}`))
	if resp.Code != http.StatusOK {
		t.Fatalf("fallback request status=%d body=%s", resp.Code, resp.Body.String())
	}
	if len(authHeaders) != 2 {
		t.Fatalf("expected primary then fallback attempts, got %d: %v", len(authHeaders), authHeaders)
	}
	if authHeaders[0] != "Bearer primary-key" || authHeaders[1] != "Bearer fallback-key" {
		t.Fatalf("unexpected auth rotation: %v", authHeaders)
	}
}

func TestLimitedFreeKeysRotateAcrossRequests(t *testing.T) {
	var authHeaders []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeaders = append(authHeaders, r.Header.Get("Authorization"))
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{{"b64_json": "ok"}},
		})
	}))
	defer upstream.Close()
	upstreamURL, _ := url.Parse(upstream.URL)

	handler := newProxyHandler(config{
		UpstreamBase:          upstreamURL,
		LimitedFreeKeys:       []string{"primary-key", "fallback-key"},
		LimitedFreeDailyMax:   10,
		LimitedFreeDaily4KMax: 5,
		RateLimitSalt:         "test-salt",
		RateLimitStorePath:    filepath.Join(t.TempDir(), "usage.json"),
	})

	firstResp := httptest.NewRecorder()
	handler.ServeHTTP(firstResp, limitedFreeJSONRequest(t, `{"n":1}`))
	if firstResp.Code != http.StatusOK {
		t.Fatalf("first request status=%d body=%s", firstResp.Code, firstResp.Body.String())
	}
	secondResp := httptest.NewRecorder()
	secondReq := limitedFreeJSONRequest(t, `{"n":1}`)
	secondReq.Header.Set(deviceHeader, "device-b")
	handler.ServeHTTP(secondResp, secondReq)
	if secondResp.Code != http.StatusOK {
		t.Fatalf("second request status=%d body=%s", secondResp.Code, secondResp.Body.String())
	}
	if len(authHeaders) != 2 {
		t.Fatalf("expected 2 upstream attempts, got %d: %v", len(authHeaders), authHeaders)
	}
	if authHeaders[0] != "Bearer primary-key" || authHeaders[1] != "Bearer fallback-key" {
		t.Fatalf("expected round-robin start keys, got %v", authHeaders)
	}
}

func TestLimitedFreeUpstreamTimeoutReturns504WithoutRetryOrQuotaCharge(t *testing.T) {
	upstreamHits := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits++
		time.Sleep(200 * time.Millisecond)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{{"b64_json": "late"}},
		})
	}))
	defer upstream.Close()
	upstreamURL, _ := url.Parse(upstream.URL)

	handler := newProxyHandler(config{
		UpstreamBase:          upstreamURL,
		LimitedFreeKey:        "test-free-key",
		LimitedFreeDailyMax:   10,
		LimitedFreeDaily4KMax: 5,
		UpstreamTimeout:       20 * time.Millisecond,
		RateLimitSalt:         "test-salt",
		RateLimitStorePath:    filepath.Join(t.TempDir(), "usage.json"),
	})

	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, limitedFreeJSONRequest(t, `{"n":1}`))
	if resp.Code != http.StatusGatewayTimeout {
		t.Fatalf("timeout request status=%d body=%s", resp.Code, resp.Body.String())
	}
	if upstreamHits != 1 {
		t.Fatalf("timeout should not be retried, upstreamHits=%d", upstreamHits)
	}
	var payload map[string]map[string]any
	if err := json.Unmarshal(resp.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload["error"]["code"] != "upstream_timeout" {
		t.Fatalf("unexpected timeout payload=%v", payload)
	}

	quotaResp := httptest.NewRecorder()
	handler.ServeHTTP(quotaResp, limitedFreeQuotaRequest())
	if quotaResp.Code != http.StatusOK {
		t.Fatalf("quota status=%d body=%s", quotaResp.Code, quotaResp.Body.String())
	}
	var quotaPayload struct {
		Quota struct {
			Used      int `json:"used"`
			Remaining int `json:"remaining"`
		} `json:"quota"`
	}
	if err := json.Unmarshal(quotaResp.Body.Bytes(), &quotaPayload); err != nil {
		t.Fatal(err)
	}
	if quotaPayload.Quota.Used != 0 || quotaPayload.Quota.Remaining != 10 {
		t.Fatalf("timeout should not consume quota, quota=%+v", quotaPayload.Quota)
	}
}

func TestCapturePromptLogFromJSONBody(t *testing.T) {
	rawBody := "{\"prompt\":\"\\n  生成 一张 海报  \\n第二行\\n\",\"n\":1}"
	req := httptest.NewRequest(http.MethodPost, "/api-proxy/v1/images/generations", bytes.NewBufferString(rawBody))
	req.Header.Set("Content-Type", "application/json")

	reader, prompt := capturePromptLog(req)
	if prompt != "生成 一张 海报 第二行" {
		t.Fatalf("unexpected prompt=%q", prompt)
	}
	body, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != rawBody {
		t.Fatalf("forward body mismatch: %s", string(body))
	}
}

func TestCapturePromptLogFromMultipartBody(t *testing.T) {
	buf := &bytes.Buffer{}
	writer := multipart.NewWriter(buf)
	if err := writer.WriteField("model", "gpt-image-2"); err != nil {
		t.Fatal(err)
	}
	if err := writer.WriteField("prompt", "\n  海报 主标题  \n第二行\n"); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api-proxy/v1/images/edits", bytes.NewReader(buf.Bytes()))
	req.Header.Set("Content-Type", writer.FormDataContentType())

	reader, prompt := capturePromptLog(req)
	if prompt != "海报 主标题 第二行" {
		t.Fatalf("unexpected prompt=%q", prompt)
	}
	body, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(body, buf.Bytes()) {
		t.Fatal("forward multipart body mismatch")
	}
}

func TestLimitedFreeDailyLimitCountsImagesNAndRejectsOverflow(t *testing.T) {
	upstreamHits := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits++
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"b64_json": "ok"}}})
	}))
	defer upstream.Close()
	upstreamURL, _ := url.Parse(upstream.URL)

	cfg := config{
		UpstreamBase:          upstreamURL,
		LimitedFreeKey:        "test-free-key",
		LimitedFreeDailyMax:   4,
		LimitedFreeDaily4KMax: 5,
		RateLimitSalt:         "test-salt",
		RateLimitStorePath:    filepath.Join(t.TempDir(), "usage.json"),
	}
	handler := newProxyHandler(cfg)

	for i := 0; i < 2; i++ {
		req := limitedFreeJSONRequest(t, `{"n":2}`)
		resp := httptest.NewRecorder()
		handler.ServeHTTP(resp, req)
		if resp.Code != http.StatusOK {
			t.Fatalf("request %d status=%d body=%s", i+1, resp.Code, resp.Body.String())
		}
	}

	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, limitedFreeJSONRequest(t, `{"n":1}`))
	if resp.Code != http.StatusTooManyRequests {
		t.Fatalf("overflow status=%d body=%s", resp.Code, resp.Body.String())
	}
	if upstreamHits != 2 {
		t.Fatalf("overflow request should not reach upstream, upstreamHits=%d", upstreamHits)
	}
}

func TestCustomKeyBypassesLimitedFreeLimit(t *testing.T) {
	upstreamHits := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits++
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
	}))
	defer upstream.Close()
	upstreamURL, _ := url.Parse(upstream.URL)

	handler := newProxyHandler(config{
		UpstreamBase:          upstreamURL,
		LimitedFreeKey:        "test-free-key",
		LimitedFreeDailyMax:   1,
		LimitedFreeDaily4KMax: 5,
		RateLimitSalt:         "test-salt",
		RateLimitStorePath:    filepath.Join(t.TempDir(), "usage.json"),
	})

	for i := 0; i < 3; i++ {
		req := httptest.NewRequest(http.MethodPost, "/api-proxy/v1/images/generations", bytes.NewBufferString(`{"n":10}`))
		req.Header.Set("Authorization", "Bearer custom-key")
		req.Header.Set("Content-Type", "application/json")
		resp := httptest.NewRecorder()
		handler.ServeHTTP(resp, req)
		if resp.Code != http.StatusOK {
			t.Fatalf("custom request %d status=%d", i+1, resp.Code)
		}
	}
	if upstreamHits != 3 {
		t.Fatalf("custom requests should all reach upstream, upstreamHits=%d", upstreamHits)
	}
}

func TestLimitedFreeResetsAcrossDays(t *testing.T) {
	limiter := &freeUsageLimiter{
		records:    map[string]usageRecord{},
		dailyMax:   1,
		daily4KMax: 5,
		salt:       "test-salt",
		storePath:  filepath.Join(t.TempDir(), "usage.json"),
		now:        func() time.Time { return time.Date(2026, 6, 10, 10, 0, 0, 0, time.Local) },
	}
	req := limitedFreeJSONRequest(t, `{}`)
	if !limiter.Reserve(req, usageCost{Total: 1}).Allowed {
		t.Fatal("first day first request should be allowed")
	}
	if limiter.Reserve(req, usageCost{Total: 1}).Allowed {
		t.Fatal("first day second request should be rejected")
	}
	limiter.now = func() time.Time { return time.Date(2026, 6, 11, 10, 0, 0, 0, time.Local) }
	if !limiter.Reserve(req, usageCost{Total: 1}).Allowed {
		t.Fatal("next day request should be allowed")
	}
}

func TestLimitedFreeRejectsTooManyImagesPerRequest(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("request over per-request limit should not be forwarded upstream")
	}))
	defer upstream.Close()

	upstreamURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	handler := newProxyHandler(config{
		UpstreamBase:          upstreamURL,
		LimitedFreeKey:        "real-free-key",
		LimitedFreeDailyMax:   10,
		LimitedFreeDaily4KMax: 5,
		RateLimitSalt:         "test-salt",
		RateLimitStorePath:    filepath.Join(t.TempDir(), "usage.json"),
	})

	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, limitedFreeJSONRequest(t, `{"n":5}`))

	if resp.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d body=%s", resp.Code, resp.Body.String())
	}
	if got := resp.Header().Get("X-Imagination-Space-Free-Max-Per-Request"); got != "2" {
		t.Fatalf("expected max per request header 2, got %q", got)
	}
	var payload map[string]map[string]any
	if err := json.Unmarshal(resp.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload["error"]["code"] != "free_request_image_limit" {
		t.Fatalf("unexpected error payload: %v", payload)
	}
}

func TestLimitedFreeAllowsModelsButRejectsNonImageEndpoints(t *testing.T) {
	upstreamHits := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits++
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "path": r.URL.Path})
	}))
	defer upstream.Close()

	upstreamURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	handler := newProxyHandler(config{
		UpstreamBase:          upstreamURL,
		LimitedFreeKey:        "real-free-key",
		LimitedFreeDailyMax:   10,
		LimitedFreeDaily4KMax: 5,
		RateLimitSalt:         "test-salt",
		RateLimitStorePath:    filepath.Join(t.TempDir(), "usage.json"),
	})

	modelsReq := httptest.NewRequest(http.MethodGet, "/api-proxy/v1/models", nil)
	modelsReq.Header.Set("Authorization", "Bearer "+limitedFreeSentinel)
	modelsResp := httptest.NewRecorder()
	handler.ServeHTTP(modelsResp, modelsReq)
	if modelsResp.Code != http.StatusOK {
		t.Fatalf("models should be allowed, got %d body=%s", modelsResp.Code, modelsResp.Body.String())
	}

	chatReq := httptest.NewRequest(http.MethodPost, "/api-proxy/v1/chat/completions", bytes.NewBufferString(`{"model":"x","messages":[]}`))
	chatReq.Header.Set("Authorization", "Bearer "+limitedFreeSentinel)
	chatReq.Header.Set("Content-Type", "application/json")
	chatResp := httptest.NewRecorder()
	handler.ServeHTTP(chatResp, chatReq)
	if chatResp.Code != http.StatusForbidden {
		t.Fatalf("chat should be rejected, got %d body=%s", chatResp.Code, chatResp.Body.String())
	}
	var payload map[string]map[string]any
	if err := json.Unmarshal(chatResp.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload["error"]["code"] != "limited_free_endpoint_not_allowed" {
		t.Fatalf("unexpected error payload: %v", payload)
	}
	if payload["error"]["message"] != "限时免费 key 仅支持图片生成/编辑相关接口，请切换为自己的 API Key 后使用其他接口。" {
		t.Fatalf("unexpected error message: %v", payload)
	}
	if upstreamHits != 1 {
		t.Fatalf("only models request should reach upstream, upstreamHits=%d", upstreamHits)
	}
}

func TestLimitedFreeQuotaEndpointReturnsUsageWithoutTouchingUpstream(t *testing.T) {
	upstreamHits := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits++
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"b64_json": "ok"}}})
	}))
	defer upstream.Close()

	upstreamURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	handler := newProxyHandler(config{
		UpstreamBase:          upstreamURL,
		LimitedFreeKey:        "real-free-key",
		LimitedFreeDailyMax:   10,
		LimitedFreeDaily4KMax: 5,
		RateLimitSalt:         "test-salt",
		RateLimitStorePath:    filepath.Join(t.TempDir(), "usage.json"),
	})

	firstResp := httptest.NewRecorder()
	handler.ServeHTTP(firstResp, limitedFreeJSONRequest(t, `{"n":2}`))
	if firstResp.Code != http.StatusOK {
		t.Fatalf("seed request status=%d body=%s", firstResp.Code, firstResp.Body.String())
	}

	quotaReq := httptest.NewRequest(http.MethodGet, "/api-proxy/v1/limited-free/quota", nil)
	quotaReq.Header.Set("Authorization", "Bearer "+limitedFreeSentinel)
	quotaReq.Header.Set(limitedFreeHeader, limitedFreeValue)
	quotaReq.Header.Set(deviceHeader, "device-a")
	quotaReq.Header.Set("User-Agent", "test-agent")
	quotaReq.Header.Set("Accept-Language", "zh-CN")
	quotaReq.RemoteAddr = "203.0.113.10:12345"

	quotaResp := httptest.NewRecorder()
	handler.ServeHTTP(quotaResp, quotaReq)
	if quotaResp.Code != http.StatusOK {
		t.Fatalf("quota status=%d body=%s", quotaResp.Code, quotaResp.Body.String())
	}

	var payload struct {
		Mode  string `json:"mode"`
		Quota struct {
			Limit       int `json:"limit"`
			Used        int `json:"used"`
			Remaining   int `json:"remaining"`
			Limit4K     int `json:"limit_4k"`
			Used4K      int `json:"used_4k"`
			Remaining4K int `json:"remaining_4k"`
		} `json:"quota"`
	}
	if err := json.Unmarshal(quotaResp.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Mode != limitedFreeValue {
		t.Fatalf("unexpected mode=%q", payload.Mode)
	}
	if payload.Quota.Used != 2 || payload.Quota.Remaining != 8 || payload.Quota.Limit != 10 {
		t.Fatalf("unexpected quota payload=%+v", payload.Quota)
	}
	if payload.Quota.Used4K != 0 || payload.Quota.Remaining4K != 5 || payload.Quota.Limit4K != 5 {
		t.Fatalf("unexpected 4k quota payload=%+v", payload.Quota)
	}
	if upstreamHits != 1 {
		t.Fatalf("quota endpoint should not hit upstream, upstreamHits=%d", upstreamHits)
	}
}

func TestLimitedFreeMultipartEditCountsNAgainstDailyLimit(t *testing.T) {
	upstreamHits := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits++
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"b64_json": "ok"}}})
	}))
	defer upstream.Close()

	upstreamURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	handler := newProxyHandler(config{
		UpstreamBase:            upstreamURL,
		LimitedFreeKey:          "real-free-key",
		LimitedFreeDailyMax:     3,
		LimitedFreeGrokDailyMax: 3,
		LimitedFreeDaily4KMax:   5,
		RateLimitSalt:           "test-salt",
		RateLimitStorePath:      filepath.Join(t.TempDir(), "usage.json"),
	})

	firstResp := httptest.NewRecorder()
	handler.ServeHTTP(firstResp, limitedFreeMultipartEditRequest(t, "2"))
	if firstResp.Code != http.StatusOK {
		t.Fatalf("first edit status=%d body=%s", firstResp.Code, firstResp.Body.String())
	}

	secondResp := httptest.NewRecorder()
	handler.ServeHTTP(secondResp, limitedFreeMultipartEditRequest(t, "2"))
	if secondResp.Code != http.StatusTooManyRequests {
		t.Fatalf("second edit should overflow daily limit, got %d body=%s", secondResp.Code, secondResp.Body.String())
	}
	if upstreamHits != 1 {
		t.Fatalf("overflow multipart edit should not reach upstream, upstreamHits=%d", upstreamHits)
	}
}

func TestLimitedFreeMultipartEditCountsInputImagesAndOutputTogether(t *testing.T) {
	upstreamHits := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits++
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"b64_json": "ok"}}})
	}))
	defer upstream.Close()

	upstreamURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	handler := newProxyHandler(config{
		UpstreamBase:            upstreamURL,
		LimitedFreeKey:          "real-free-key",
		LimitedFreeDailyMax:     4,
		LimitedFreeGrokDailyMax: 4,
		LimitedFreeDaily4KMax:   5,
		RateLimitSalt:           "test-salt",
		RateLimitStorePath:      filepath.Join(t.TempDir(), "usage.json"),
	})

	firstResp := httptest.NewRecorder()
	handler.ServeHTTP(firstResp, limitedFreeMultipartEditRequestWithImages(t, "2", "grok-image-edit", 2))
	if firstResp.Code != http.StatusOK {
		t.Fatalf("first edit status=%d body=%s", firstResp.Code, firstResp.Body.String())
	}

	secondResp := httptest.NewRecorder()
	handler.ServeHTTP(secondResp, limitedFreeJSONRequest(t, `{"model":"grok-image","n":1}`))
	if secondResp.Code != http.StatusTooManyRequests {
		t.Fatalf("second request should overflow after 2 input + 2 output cost, got %d body=%s", secondResp.Code, secondResp.Body.String())
	}
	if upstreamHits != 1 {
		t.Fatalf("overflow request should not reach upstream, upstreamHits=%d", upstreamHits)
	}
}

func TestLimitedFreeRoutesSelectedModelToIndependentKey(t *testing.T) {
	var authHeaders []string
	var requestHosts []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeaders = append(authHeaders, r.Header.Get("Authorization"))
		requestHosts = append(requestHosts, r.Host)
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"b64_json": "ok"}}})
	}))
	defer upstream.Close()
	upstreamURL, _ := url.Parse(upstream.URL)
	gptUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeaders = append(authHeaders, r.Header.Get("Authorization"))
		requestHosts = append(requestHosts, r.Host)
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"b64_json": "ok"}}})
	}))
	defer gptUpstream.Close()
	gptUpstreamURL, _ := url.Parse(gptUpstream.URL)

	handler := newProxyHandler(config{
		UpstreamBase:            upstreamURL,
		LimitedFreeKey:          "test-free-key",
		LimitedFreeDailyMax:     2,
		LimitedFreeGrokDailyMax: 10,
		LimitedFreeDaily4KMax:   5,
		GPTFallbackBase:         gptUpstreamURL,
		GPTFallbackKey:          "gpt-free-key",
		RateLimitSalt:           "test-salt",
		RateLimitStorePath:      filepath.Join(t.TempDir(), "usage.json"),
	})

	gptResp := httptest.NewRecorder()
	handler.ServeHTTP(gptResp, limitedFreeJSONRequest(t, `{"model":"gpt-image-2","n":1}`))
	if gptResp.Code != http.StatusOK {
		t.Fatalf("GPT selection status=%d body=%s", gptResp.Code, gptResp.Body.String())
	}

	grokResp := httptest.NewRecorder()
	handler.ServeHTTP(grokResp, limitedFreeJSONRequest(t, `{"model":"grok-imagine-1.0","n":1}`))
	if grokResp.Code != http.StatusOK {
		t.Fatalf("Grok selection should remain available, status=%d body=%s", grokResp.Code, grokResp.Body.String())
	}
	if len(authHeaders) != 2 || authHeaders[0] != "Bearer gpt-free-key" || authHeaders[1] != "Bearer test-free-key" {
		t.Fatalf("authorization routing = %#v", authHeaders)
	}
	if len(requestHosts) != 2 || requestHosts[0] != gptUpstreamURL.Host || requestHosts[1] != upstreamURL.Host {
		t.Fatalf("upstream routing = %#v", requestHosts)
	}
}

func TestHasUsableImageResultRequiresUsableURLOrBase64(t *testing.T) {
	headers := http.Header{"Content-Type": []string{"application/json"}}
	for _, test := range []struct {
		name string
		body string
		want bool
	}{
		{name: "valid URL", body: `{"data":[{"url":"https://images.example.test/result.png"}]}`, want: true},
		{name: "valid base64", body: `{"data":[{"b64_json":"aW1hZ2U="}]}`, want: true},
		{name: "empty item", body: `{"data":[{}]}`, want: false},
		{name: "invalid URL", body: `{"data":[{"url":"javascript:alert(1)"}]}`, want: false},
		{name: "invalid base64", body: `{"data":[{"b64_json":"not-base64!"}]}`, want: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := hasUsableImageResult(http.StatusOK, headers, []byte(test.body)); got != test.want {
				t.Fatalf("hasUsableImageResult()=%t, want %t", got, test.want)
			}
		})
	}
}

func TestLimitedFree4KGenerationDoesNotReachUpstreamOrConsumeQuota(t *testing.T) {
	upstreamHits := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits++
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
	}))
	defer upstream.Close()

	upstreamURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	handler := newProxyHandler(config{
		UpstreamBase:          upstreamURL,
		LimitedFreeKey:        "real-free-key",
		LimitedFreeDailyMax:   10,
		LimitedFreeDaily4KMax: 5,
		RateLimitSalt:         "test-salt",
		RateLimitStorePath:    filepath.Join(t.TempDir(), "usage.json"),
	})

	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, limitedFreeJSONRequest(t, `{"n":1,"size":"2304x3456"}`))
	if resp.Code != http.StatusBadRequest {
		t.Fatalf("4k request should be rejected, got %d body=%s", resp.Code, resp.Body.String())
	}
	var payload map[string]map[string]any
	if err := json.Unmarshal(resp.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload["error"]["code"] != "free_request_4k_not_allowed" {
		t.Fatalf("unexpected 4k error payload: %v", payload)
	}
	if upstreamHits != 0 {
		t.Fatalf("limited-free 4k request should not reach upstream, upstreamHits=%d", upstreamHits)
	}

	quotaResp := httptest.NewRecorder()
	handler.ServeHTTP(quotaResp, limitedFreeQuotaRequest())
	if quotaResp.Code != http.StatusOK {
		t.Fatalf("quota status=%d body=%s", quotaResp.Code, quotaResp.Body.String())
	}
	var quotaPayload struct {
		Quota struct {
			Used        int `json:"used"`
			Remaining   int `json:"remaining"`
			Used4K      int `json:"used_4k"`
			Remaining4K int `json:"remaining_4k"`
			Limit4K     int `json:"limit_4k"`
		} `json:"quota"`
	}
	if err := json.Unmarshal(quotaResp.Body.Bytes(), &quotaPayload); err != nil {
		t.Fatal(err)
	}
	if quotaPayload.Quota.Used != 0 || quotaPayload.Quota.Remaining != 10 || quotaPayload.Quota.Used4K != 0 || quotaPayload.Quota.Remaining4K != 5 || quotaPayload.Quota.Limit4K != 5 {
		t.Fatalf("unexpected quota payload=%+v", quotaPayload.Quota)
	}
}

func TestLimitedFreeMultipart4KEditIsRejectedBeforeUpstream(t *testing.T) {
	upstreamHits := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits++
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"b64_json": "ok"}}})
	}))
	defer upstream.Close()

	upstreamURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	handler := newProxyHandler(config{
		UpstreamBase:          upstreamURL,
		LimitedFreeKey:        "real-free-key",
		LimitedFreeDailyMax:   10,
		LimitedFreeDaily4KMax: 5,
		RateLimitSalt:         "test-salt",
		RateLimitStorePath:    filepath.Join(t.TempDir(), "usage.json"),
	})

	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, limitedFreeMultipartEditRequestWithSize(t, "2", "2304x3456"))
	if resp.Code != http.StatusBadRequest {
		t.Fatalf("4k edit should be rejected, got %d body=%s", resp.Code, resp.Body.String())
	}
	if !bytes.Contains(resp.Body.Bytes(), []byte(`"code":"free_request_4k_not_allowed"`)) {
		t.Fatalf("expected 4k rejection code, body=%s", resp.Body.String())
	}
	if upstreamHits != 0 {
		t.Fatalf("limited-free 4k edit should not reach upstream, upstreamHits=%d", upstreamHits)
	}
}

func limitedFreeJSONRequest(t *testing.T, body string) *http.Request {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api-proxy/v1/images/generations", bytes.NewBufferString(body))
	req.Header.Set("Authorization", "Bearer "+limitedFreeSentinel)
	req.Header.Set(limitedFreeHeader, limitedFreeValue)
	req.Header.Set(deviceHeader, "device-a")
	req.Header.Set("User-Agent", "test-agent")
	req.Header.Set("Accept-Language", "zh-CN")
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = "203.0.113.10:12345"
	return req
}

func limitedFreeQuotaRequest() *http.Request {
	req := httptest.NewRequest(http.MethodGet, "/api-proxy/v1/limited-free/quota", nil)
	req.Header.Set("Authorization", "Bearer "+limitedFreeSentinel)
	req.Header.Set(limitedFreeHeader, limitedFreeValue)
	req.Header.Set(deviceHeader, "device-a")
	req.Header.Set("User-Agent", "test-agent")
	req.Header.Set("Accept-Language", "zh-CN")
	req.RemoteAddr = "203.0.113.10:12345"
	return req
}

func limitedFreeMultipartEditRequest(t *testing.T, n string) *http.Request {
	return limitedFreeMultipartEditRequestWithSize(t, n, "")
}

func limitedFreeMultipartEditRequestWithSize(t *testing.T, n string, size string) *http.Request {
	return limitedFreeMultipartEditRequestWithModelSizeImages(t, n, "grok-image-edit", size, 1)
}

func limitedFreeMultipartEditRequestWithImages(t *testing.T, n string, model string, imageCount int) *http.Request {
	return limitedFreeMultipartEditRequestWithModelSizeImages(t, n, model, "", imageCount)
}

func limitedFreeMultipartEditRequestWithModelSizeImages(t *testing.T, n string, model string, size string, imageCount int) *http.Request {
	t.Helper()
	buf := &bytes.Buffer{}
	writer := multipart.NewWriter(buf)
	if err := writer.WriteField("model", model); err != nil {
		t.Fatal(err)
	}
	if err := writer.WriteField("prompt", "把猫改成橘色"); err != nil {
		t.Fatal(err)
	}
	if err := writer.WriteField("n", n); err != nil {
		t.Fatal(err)
	}
	if size != "" {
		if err := writer.WriteField("size", size); err != nil {
			t.Fatal(err)
		}
	}
	if imageCount < 1 {
		imageCount = 1
	}
	for i := 0; i < imageCount; i++ {
		part, err := writer.CreateFormFile("image[]", fmt.Sprintf("original-%d.png", i+1))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := part.Write([]byte("fake-png")); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api-proxy/v1/images/edits", bytes.NewReader(buf.Bytes()))
	req.Header.Set("Authorization", "Bearer "+limitedFreeSentinel)
	req.Header.Set(limitedFreeHeader, limitedFreeValue)
	req.Header.Set(deviceHeader, "device-a")
	req.Header.Set("User-Agent", "test-agent")
	req.Header.Set("Accept-Language", "zh-CN")
	req.Header.Set("Content-Type", writer.FormDataContentType())
	req.RemoteAddr = "203.0.113.10:12345"
	return req
}

func TestLimitedFreeFailedUpstreamDoesNotConsumeDailyQuota(t *testing.T) {
	upstreamHits := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits++
		if upstreamHits == 1 {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": map[string]any{"message": "upstream failed"}})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"b64_json": "ok"}}})
	}))
	defer upstream.Close()
	upstreamURL, _ := url.Parse(upstream.URL)

	handler := newProxyHandler(config{
		UpstreamBase:          upstreamURL,
		LimitedFreeKey:        "test-free-key",
		LimitedFreeDailyMax:   1,
		LimitedFreeDaily4KMax: 5,
		RateLimitSalt:         "test-salt",
		RateLimitStorePath:    filepath.Join(t.TempDir(), "usage.json"),
	})

	failedResp := httptest.NewRecorder()
	handler.ServeHTTP(failedResp, limitedFreeJSONRequest(t, `{"n":1}`))
	if failedResp.Code != http.StatusInternalServerError {
		t.Fatalf("failed upstream status=%d body=%s", failedResp.Code, failedResp.Body.String())
	}

	successResp := httptest.NewRecorder()
	handler.ServeHTTP(successResp, limitedFreeJSONRequest(t, `{"n":1}`))
	if successResp.Code != http.StatusOK {
		t.Fatalf("success after failed request should still be allowed, status=%d body=%s", successResp.Code, successResp.Body.String())
	}

	overflowResp := httptest.NewRecorder()
	handler.ServeHTTP(overflowResp, limitedFreeJSONRequest(t, `{"n":1}`))
	if overflowResp.Code != http.StatusTooManyRequests {
		t.Fatalf("successful request should consume quota; overflow status=%d body=%s", overflowResp.Code, overflowResp.Body.String())
	}
	if upstreamHits != 2 {
		t.Fatalf("overflow should not reach upstream, upstreamHits=%d", upstreamHits)
	}
}

func TestLimitedFreeEmptySuccessBodyRetriesAndStillConsumesQuotaOnce(t *testing.T) {
	useFastImageRetryBackoff(t)
	upstreamHits := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits++
		if upstreamHits == 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"b64_json": "ok"}}})
	}))
	defer upstream.Close()
	upstreamURL, _ := url.Parse(upstream.URL)

	handler := newProxyHandler(config{
		UpstreamBase:          upstreamURL,
		LimitedFreeKey:        "test-free-key",
		LimitedFreeDailyMax:   1,
		LimitedFreeDaily4KMax: 5,
		RateLimitSalt:         "test-salt",
		RateLimitStorePath:    filepath.Join(t.TempDir(), "usage.json"),
	})

	retryResp := httptest.NewRecorder()
	handler.ServeHTTP(retryResp, limitedFreeJSONRequest(t, `{"n":1}`))
	if retryResp.Code != http.StatusOK {
		t.Fatalf("empty-body retry status=%d body=%s", retryResp.Code, retryResp.Body.String())
	}
	if upstreamHits != 2 {
		t.Fatalf("expected retry after empty success body, upstreamHits=%d", upstreamHits)
	}

	overflowResp := httptest.NewRecorder()
	handler.ServeHTTP(overflowResp, limitedFreeJSONRequest(t, `{"n":1}`))
	if overflowResp.Code != http.StatusTooManyRequests {
		t.Fatalf("successful retried request should consume quota once; overflow status=%d body=%s", overflowResp.Code, overflowResp.Body.String())
	}
}

func TestLimitedFreePermanentEmptySuccessBodyDoesNotConsumeQuota(t *testing.T) {
	useFastImageRetryBackoff(t)
	upstreamHits := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits++
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()
	upstreamURL, _ := url.Parse(upstream.URL)

	handler := newProxyHandler(config{
		UpstreamBase:          upstreamURL,
		LimitedFreeKey:        "test-free-key",
		LimitedFreeDailyMax:   1,
		LimitedFreeDaily4KMax: 5,
		RateLimitSalt:         "test-salt",
		RateLimitStorePath:    filepath.Join(t.TempDir(), "usage.json"),
	})

	failedResp := httptest.NewRecorder()
	handler.ServeHTTP(failedResp, limitedFreeJSONRequest(t, `{"n":1}`))
	if failedResp.Code != http.StatusBadGateway {
		t.Fatalf("permanent empty upstream status=%d body=%s", failedResp.Code, failedResp.Body.String())
	}
	if upstreamHits != maxImageRetryCount {
		t.Fatalf("expected %d upstream attempts, got %d", maxImageRetryCount, upstreamHits)
	}
	if !bytes.Contains(failedResp.Body.Bytes(), []byte("本次不扣免费次数")) {
		t.Fatalf("expected no-charge hint, body=%s", failedResp.Body.String())
	}

	upstream.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits++
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"b64_json": "ok"}}})
	})

	successResp := httptest.NewRecorder()
	handler.ServeHTTP(successResp, limitedFreeJSONRequest(t, `{"n":1}`))
	if successResp.Code != http.StatusOK {
		t.Fatalf("success after permanent empty body should still be allowed, status=%d body=%s", successResp.Code, successResp.Body.String())
	}

	overflowResp := httptest.NewRecorder()
	handler.ServeHTTP(overflowResp, limitedFreeJSONRequest(t, `{"n":1}`))
	if overflowResp.Code != http.StatusTooManyRequests {
		t.Fatalf("successful request should consume quota once; overflow status=%d body=%s", overflowResp.Code, overflowResp.Body.String())
	}
}

func TestLimitedFreeRejectsMoreThanTwoImagesPerRequest(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("overflow request should not reach upstream")
	}))
	defer upstream.Close()
	upstreamURL, _ := url.Parse(upstream.URL)

	handler := newProxyHandler(config{
		UpstreamBase:          upstreamURL,
		LimitedFreeKey:        "test-free-key",
		LimitedFreeDailyMax:   10,
		LimitedFreeDaily4KMax: 5,
		RateLimitSalt:         "test-salt",
		RateLimitStorePath:    filepath.Join(t.TempDir(), "usage.json"),
	})

	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, limitedFreeJSONRequest(t, `{"n":3,"size":"1024x1024"}`))
	if resp.Code != http.StatusBadRequest {
		t.Fatalf("expected request image limit, status=%d body=%s", resp.Code, resp.Body.String())
	}
	if !bytes.Contains(resp.Body.Bytes(), []byte(`"code":"free_request_image_limit"`)) || !bytes.Contains(resp.Body.Bytes(), []byte(`"limit":2`)) {
		t.Fatalf("expected limit=2 code, body=%s", resp.Body.String())
	}
}

func TestLimitedFreeRejects4KRequest(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("4K request should not reach upstream")
	}))
	defer upstream.Close()
	upstreamURL, _ := url.Parse(upstream.URL)

	handler := newProxyHandler(config{
		UpstreamBase:          upstreamURL,
		LimitedFreeKey:        "test-free-key",
		LimitedFreeDailyMax:   10,
		LimitedFreeDaily4KMax: 5,
		RateLimitSalt:         "test-salt",
		RateLimitStorePath:    filepath.Join(t.TempDir(), "usage.json"),
	})

	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, limitedFreeJSONRequest(t, `{"n":1,"size":"3840x2160"}`))
	if resp.Code != http.StatusBadRequest {
		t.Fatalf("expected 4K rejection, status=%d body=%s", resp.Code, resp.Body.String())
	}
	if !bytes.Contains(resp.Body.Bytes(), []byte(`"code":"free_request_4k_not_allowed"`)) {
		t.Fatalf("expected 4K rejection code, body=%s", resp.Body.String())
	}
}
