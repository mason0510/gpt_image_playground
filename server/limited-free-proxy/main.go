package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/textproto"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	limitedFreeSentinel           = "__IMAGINATION_SPACE_LIMITED_FREE_KEY__"
	limitedFreeHeader             = "X-Imagination-Space-Key-Mode"
	limitedFreeValue              = "limited-free"
	deviceHeader                  = "X-Imagination-Space-Device-Fingerprint"
	defaultDailyLimit             = 5
	defaultGrokDailyLimit         = 10
	defaultDaily4KLimit           = 5
	maxImagesPerRequest           = 2
	fourKPixelThreshold           = 6_000_000
	maxImageRetryCount            = 5
	imageRetryBackoffSeconds      = 10
	defaultUpstreamTimeoutSeconds = 240
)

var hopByHopHeaders = map[string]struct{}{
	"Connection":          {},
	"Keep-Alive":          {},
	"Proxy-Authenticate":  {},
	"Proxy-Authorization": {},
	"Te":                  {},
	"Trailer":             {},
	"Transfer-Encoding":   {},
	"Upgrade":             {},
}

type config struct {
	ListenAddr              string
	UpstreamBase            *url.URL
	LimitedFreeKey          string
	LimitedFreeKeys         []string
	LimitedFreeDailyMax     int
	LimitedFreeGrokDailyMax int
	LimitedFreeDaily4KMax   int
	UpstreamTimeout         time.Duration
	GPTFallbackBase         *url.URL
	GPTFallbackKey          string
	GPTFallbackTimeout      time.Duration
	GPTFallbackModel        string
	RateLimitSalt           string
	RateLimitStorePath      string
}

type limitedFreeKeyRing struct {
	mu   sync.Mutex
	keys []string
	next int
}

type usageRecord struct {
	Day     string `json:"day"`
	Count   int    `json:"count"`
	Count4K int    `json:"count_4k,omitempty"`
}

type usageSnapshot struct {
	Day         string `json:"day"`
	Channel     string `json:"channel"`
	Limit       int    `json:"limit"`
	Used        int    `json:"used"`
	Remaining   int    `json:"remaining"`
	Limit4K     int    `json:"limit_4k"`
	Used4K      int    `json:"used_4k"`
	Remaining4K int    `json:"remaining_4k"`
}

type freeUsageLimiter struct {
	mu           sync.Mutex
	records      map[string]usageRecord
	dailyMax     int
	grokDailyMax int
	daily4KMax   int
	salt         string
	storePath    string
	now          func() time.Time
}

type usageCost struct {
	Total   int
	Output  int
	FourK   int
	Channel string
	Model   string
}

func main() {
	cfg, err := loadConfig()
	if err != nil {
		log.Fatalf("配置错误: %v", err)
	}

	server := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           newProxyHandler(cfg),
		ReadHeaderTimeout: 30 * time.Second,
	}

	log.Printf(
		"imagination-space-api-proxy listening on %s upstream=%s upstream_timeout=%s gpt_fallback_configured=%t gpt_fallback_timeout=%s limited_free_key_configured=%t limited_free_key_count=%d limited_free_gpt_daily_max=%d limited_free_grok_daily_max=%d rate_limit_store_configured=%t",
		cfg.ListenAddr,
		cfg.UpstreamBase.Redacted(),
		normalizeUpstreamTimeout(cfg).String(),
		cfg.GPTFallbackBase != nil && cfg.GPTFallbackKey != "",
		normalizeGPTFallbackTimeout(cfg).String(),
		limitedFreeKeyCount(cfg) > 0,
		limitedFreeKeyCount(cfg),
		cfg.LimitedFreeDailyMax,
		cfg.LimitedFreeGrokDailyMax,
		cfg.RateLimitStorePath != "",
	)
	if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("服务退出: %v", err)
	}
}

func loadConfig() (config, error) {
	listenAddr := strings.TrimSpace(os.Getenv("LISTEN_ADDR"))
	if listenAddr == "" {
		listenAddr = "127.0.0.1:48190"
	}

	upstreamRaw := strings.TrimSpace(os.Getenv("UPSTREAM_BASE_URL"))
	if upstreamRaw == "" {
		upstreamRaw = "https://grok.tap365.org"
	}
	upstream, err := url.Parse(upstreamRaw)
	if err != nil || upstream.Scheme == "" || upstream.Host == "" {
		return config{}, fmt.Errorf("UPSTREAM_BASE_URL 无效")
	}
	upstream.Path = strings.TrimRight(upstream.Path, "/")

	dailyMax := defaultDailyLimit
	if raw := strings.TrimSpace(os.Getenv("IMAGINATION_SPACE_LIMITED_FREE_DAILY_MAX")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 {
			return config{}, fmt.Errorf("IMAGINATION_SPACE_LIMITED_FREE_DAILY_MAX 必须是正整数")
		}
		dailyMax = parsed
	}
	grokDailyMax := defaultGrokDailyLimit
	if raw := strings.TrimSpace(os.Getenv("IMAGINATION_SPACE_LIMITED_FREE_GROK_DAILY_MAX")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 {
			return config{}, fmt.Errorf("IMAGINATION_SPACE_LIMITED_FREE_GROK_DAILY_MAX 必须是正整数")
		}
		grokDailyMax = parsed
	}
	daily4KMax := defaultDaily4KLimit
	if raw := strings.TrimSpace(os.Getenv("IMAGINATION_SPACE_LIMITED_FREE_DAILY_4K_MAX")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 {
			return config{}, fmt.Errorf("IMAGINATION_SPACE_LIMITED_FREE_DAILY_4K_MAX 必须是正整数")
		}
		daily4KMax = parsed
	}
	upstreamTimeout := time.Duration(defaultUpstreamTimeoutSeconds) * time.Second
	if raw := strings.TrimSpace(os.Getenv("IMAGINATION_SPACE_UPSTREAM_TIMEOUT_SECONDS")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 {
			return config{}, fmt.Errorf("IMAGINATION_SPACE_UPSTREAM_TIMEOUT_SECONDS 必须是正整数")
		}
		upstreamTimeout = time.Duration(parsed) * time.Second
	}
	gptFallbackBase, err := optionalConfigURL("IMAGINATION_SPACE_GPT_FALLBACK_BASE_URL")
	if err != nil {
		return config{}, err
	}
	gptFallbackTimeout := upstreamTimeout
	if raw := strings.TrimSpace(os.Getenv("IMAGINATION_SPACE_GPT_FALLBACK_TIMEOUT_SECONDS")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 {
			return config{}, fmt.Errorf("IMAGINATION_SPACE_GPT_FALLBACK_TIMEOUT_SECONDS 必须是正整数")
		}
		gptFallbackTimeout = time.Duration(parsed) * time.Second
	}
	gptFallbackModel := strings.TrimSpace(os.Getenv("IMAGINATION_SPACE_GPT_FALLBACK_MODEL"))
	if gptFallbackModel == "" {
		gptFallbackModel = "gpt-image-2"
	}

	limitedFreeKeys := parseLimitedFreeKeys(
		os.Getenv("IMAGINATION_SPACE_LIMITED_FREE_API_KEY"),
		os.Getenv("IMAGINATION_SPACE_LIMITED_FREE_API_KEYS"),
		os.Getenv("IMAGINATION_SPACE_LIMITED_FREE_FALLBACK_API_KEY"),
	)
	limitedFreeKey := ""
	if len(limitedFreeKeys) > 0 {
		limitedFreeKey = limitedFreeKeys[0]
	}

	return config{
		ListenAddr:              listenAddr,
		UpstreamBase:            upstream,
		LimitedFreeKey:          limitedFreeKey,
		LimitedFreeKeys:         limitedFreeKeys,
		LimitedFreeDailyMax:     dailyMax,
		LimitedFreeGrokDailyMax: grokDailyMax,
		LimitedFreeDaily4KMax:   daily4KMax,
		UpstreamTimeout:         upstreamTimeout,
		GPTFallbackBase:         gptFallbackBase,
		GPTFallbackKey:          strings.TrimSpace(os.Getenv("IMAGINATION_SPACE_GPT_FALLBACK_API_KEY")),
		GPTFallbackTimeout:      gptFallbackTimeout,
		GPTFallbackModel:        gptFallbackModel,
		RateLimitSalt:           strings.TrimSpace(os.Getenv("IMAGINATION_SPACE_RATE_LIMIT_SALT")),
		RateLimitStorePath:      strings.TrimSpace(os.Getenv("IMAGINATION_SPACE_RATE_LIMIT_STORE_PATH")),
	}, nil
}

func optionalConfigURL(envName string) (*url.URL, error) {
	raw := strings.TrimSpace(os.Getenv(envName))
	if raw == "" {
		return nil, nil
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return nil, fmt.Errorf("%s 无效", envName)
	}
	parsed.Path = strings.TrimRight(parsed.Path, "/")
	return parsed, nil
}

func normalizeUpstreamTimeout(cfg config) time.Duration {
	if cfg.UpstreamTimeout > 0 {
		return cfg.UpstreamTimeout
	}
	return time.Duration(defaultUpstreamTimeoutSeconds) * time.Second
}

func normalizeGPTFallbackTimeout(cfg config) time.Duration {
	if cfg.GPTFallbackTimeout > 0 {
		return cfg.GPTFallbackTimeout
	}
	return normalizeUpstreamTimeout(cfg)
}

func parseLimitedFreeKeys(values ...string) []string {
	seen := map[string]struct{}{}
	keys := make([]string, 0, len(values))
	for _, raw := range values {
		for _, candidate := range strings.FieldsFunc(raw, func(r rune) bool {
			return r == ',' || r == '\n' || r == '\r' || r == '\t' || r == ' '
		}) {
			key := strings.TrimSpace(candidate)
			if key == "" {
				continue
			}
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
			keys = append(keys, key)
		}
	}
	return keys
}

func limitedFreeKeysFromConfig(cfg config) []string {
	if len(cfg.LimitedFreeKeys) > 0 {
		return parseLimitedFreeKeys(strings.Join(cfg.LimitedFreeKeys, "\n"))
	}
	return parseLimitedFreeKeys(cfg.LimitedFreeKey)
}

func limitedFreeKeyCount(cfg config) int {
	return len(limitedFreeKeysFromConfig(cfg))
}

func newLimitedFreeKeyRing(cfg config) *limitedFreeKeyRing {
	return &limitedFreeKeyRing{keys: limitedFreeKeysFromConfig(cfg)}
}

func (r *limitedFreeKeyRing) Count() int {
	if r == nil {
		return 0
	}
	return len(r.keys)
}

func (r *limitedFreeKeyRing) KeysForRequest() []string {
	if r == nil || len(r.keys) == 0 {
		return nil
	}
	r.mu.Lock()
	start := r.next
	r.next = (r.next + 1) % len(r.keys)
	r.mu.Unlock()

	keys := make([]string, 0, len(r.keys))
	for i := 0; i < len(r.keys); i++ {
		keys = append(keys, r.keys[(start+i)%len(r.keys)])
	}
	return keys
}

func newProxyHandler(cfg config) http.Handler {
	upstreamTimeout := normalizeUpstreamTimeout(cfg)
	client := &http.Client{Timeout: upstreamTimeout}
	gptFallbackClient := &http.Client{Timeout: normalizeGPTFallbackTimeout(cfg)}
	limiter := newFreeUsageLimiter(cfg)
	keyRing := newLimitedFreeKeyRing(cfg)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
			return
		}

		limitedFree := isLimitedFreeRequest(r)
		if limitedFree && isLimitedFreeQuotaRequest(r) {
			snapshot := limiter.Snapshot(r)
			writeJSON(w, http.StatusOK, map[string]any{
				"mode":      limitedFreeValue,
				"quota":     snapshot,
				"timestamp": time.Now().Format(time.RFC3339),
			})
			return
		}
		var limitedFreeReservation *quotaReservation
		var limitedFreeCost usageCost
		limitedFreeDirectGPT := false
		limitedFreeChargeable := false
		defer func() {
			if limitedFreeReservation != nil && !limitedFreeChargeable {
				limitedFreeReservation.Rollback()
			}
		}()
		if limitedFree {
			if keyRing.Count() == 0 {
				writeProxyError(w, http.StatusServiceUnavailable, "限时免费 key 暂不可用，请填写自己的 API Key")
				return
			}
			cost, body, err := readLimitedFreeRouteCost(r)
			if err != nil {
				var routeErr limitedFreeRouteError
				if errors.As(err, &routeErr) {
					writeJSON(w, http.StatusForbidden, map[string]any{
						"error": map[string]any{
							"message": "限时免费 key 仅支持图片生成/编辑相关接口，请切换为自己的 API Key 后使用其他接口。",
							"type":    "invalid_request_error",
							"code":    "limited_free_endpoint_not_allowed",
						},
					})
					return
				}
				writeProxyError(w, http.StatusBadRequest, "限时免费额度校验失败：请求体格式无效")
				return
			}
			if body != nil {
				r.Body = io.NopCloser(bytes.NewReader(body))
			}
			if cost.Total > 0 {
				limitedFreeCost = cost
				limitedFreeDirectGPT = isGPTImageModel(cost.Model)
				if strings.TrimSpace(cost.Model) != "" && !isGrokImageModel(cost.Model) && !limitedFreeDirectGPT {
					writeJSON(w, http.StatusForbidden, map[string]any{
						"error": map[string]any{
							"message": "限时免费模式只支持 grok-imagine-1.0 或 gpt-image-2。",
							"type":    "invalid_request_error",
							"code":    "limited_free_model_not_allowed",
						},
					})
					return
				}
				if limitedFreeDirectGPT && strings.TrimSpace(cfg.GPTFallbackKey) == "" {
					writeProxyError(w, http.StatusServiceUnavailable, "GPT 图片体验 key 暂不可用，请选择 Grok 图片或稍后再试")
					return
				}
				if cost.FourK > 0 {
					writeJSON(w, http.StatusBadRequest, map[string]any{
						"error": map[string]any{
							"message": "限时免费 key 只开放 1K / 2K；如需 4K，请切换为自己的 API Key。",
							"type":    "invalid_request_error",
							"code":    "free_request_4k_not_allowed",
						},
					})
					return
				}
				if cost.Output > maxImagesPerRequest {
					w.Header().Set("X-Imagination-Space-Free-Max-Per-Request", strconv.Itoa(maxImagesPerRequest))
					writeJSON(w, http.StatusBadRequest, map[string]any{
						"error": map[string]any{
							"message":   fmt.Sprintf("限时免费 key 每次请求最多生成 %d 张图，请降低数量后重试。", maxImagesPerRequest),
							"type":      "invalid_request_error",
							"code":      "free_request_image_limit",
							"limit":     maxImagesPerRequest,
							"requested": cost.Output,
						},
					})
					return
				}
				result := limiter.Reserve(r, cost)
				if !result.Allowed {
					if cost.FourK > 0 && result.Remaining4K == 0 {
						writeJSON(w, http.StatusTooManyRequests, map[string]any{
							"error": map[string]any{
								"message": "限时免费 key 的 4K 图片今日免费体验额度已用完（每天最多 5 张）。请明天再试，或切换为自己的 API Key。",
								"type":    "rate_limit_exceeded",
								"code":    "free_daily_4k_limit",
							},
						})
						return
					}
					writeJSON(w, http.StatusTooManyRequests, map[string]any{
						"error": map[string]any{
							"message": "限时免费 key 今日免费体验额度已用完。请明天再试，或切换为自己的 API Key。",
							"type":    "rate_limit_exceeded",
							"code":    "free_daily_limit",
						},
					})
					return
				}
				limitedFreeReservation = result.Reservation
			}
		}

		requestBodyForForward, imageLog := captureImageRequestLog(r)
		promptLog := imageLog.Prompt
		if promptLog != "" {
			log.Printf("image_request_prompt trace_id=%s method=%s path=%s content_type=%q prompt=%q", clientTraceID(r), r.Method, sanitizePath(r.URL), r.Header.Get("Content-Type"), promptLog)
		}
		if imageLog.HasParams {
			log.Printf(
				"image_request_params trace_id=%s method=%s path=%s content_type=%q model=%q size=%q n=%d requested_4k=%t",
				clientTraceID(r),
				r.Method,
				sanitizePath(r.URL),
				r.Header.Get("Content-Type"),
				imageLog.Model,
				imageLog.Size,
				imageLog.N,
				is4KSize(imageLog.Size),
			)
		}

		upstreamURL := buildUpstreamURL(cfg.UpstreamBase, r.URL)
		outReq, err := http.NewRequestWithContext(r.Context(), r.Method, upstreamURL.String(), requestBodyForForward)
		if err != nil {
			writeProxyError(w, http.StatusBadGateway, "代理请求创建失败")
			return
		}
		copyRequestHeaders(outReq.Header, r.Header)
		setForwardedHeaders(outReq, r)

		var limitedFreeAuthKeys []string
		if limitedFree {
			if limitedFreeDirectGPT {
				if cfg.GPTFallbackBase == nil {
					writeProxyError(w, http.StatusServiceUnavailable, "GPT 图片上游暂不可用，请选择 Grok 图片或稍后再试")
					return
				}
				outReq.URL = buildUpstreamURL(cfg.GPTFallbackBase, r.URL)
				outReq.Host = ""
				limitedFreeAuthKeys = []string{cfg.GPTFallbackKey}
			} else {
				limitedFreeAuthKeys = keyRing.KeysForRequest()
			}
			if len(limitedFreeAuthKeys) > 0 {
				outReq.Header.Set("Authorization", "Bearer "+limitedFreeAuthKeys[0])
			}
			outReq.Header.Del(limitedFreeHeader)
			outReq.Header.Del(deviceHeader)
		}

		resp, respBody, err := doUpstreamRequestWithRetry(client, outReq, limitedFreeAuthKeys)
		if shouldUseGPTFallback(cfg, limitedFree, imageLog, r, resp, respBody, err) {
			fallbackReq, fallbackErr := buildGPTFallbackRequest(outReq, cfg)
			if fallbackErr != nil {
				log.Printf("gpt_fallback_request_build_error method=%s path=%s err=%v", r.Method, sanitizePath(r.URL), fallbackErr)
			} else {
				if limitedFreeReservation != nil {
					limitedFreeReservation.Rollback()
					limitedFreeReservation = nil
					limitedFreeCost.Channel = defaultImageQuotaChannel
					gptResult := limiter.Reserve(r, limitedFreeCost)
					if !gptResult.Allowed {
						writeJSON(w, http.StatusTooManyRequests, map[string]any{
							"error": map[string]any{
								"message": "Grok 图片上游暂不可用，自动回退的 GPT 图片今日免费体验额度已用完。请明天再试，或切换为自己的 API Key。",
								"type":    "rate_limit_exceeded",
								"code":    "free_gpt_fallback_daily_limit",
							},
						})
						return
					}
					limitedFreeReservation = gptResult.Reservation
				}
				log.Printf(
					"gpt_fallback_start trace_id=%s method=%s path=%s primary_status=%d primary_error=%q fallback_model=%q",
					clientTraceID(r),
					r.Method,
					sanitizePath(r.URL),
					responseStatusCode(resp),
					errorText(err),
					cfg.GPTFallbackModel,
				)
				resp, respBody, err = doUpstreamRequestWithRetry(gptFallbackClient, fallbackReq, nil)
				if err != nil {
					log.Printf("gpt_fallback_error trace_id=%s method=%s path=%s err=%v", clientTraceID(r), r.Method, sanitizePath(r.URL), err)
				} else {
					log.Printf("gpt_fallback_result trace_id=%s method=%s path=%s status=%d", clientTraceID(r), r.Method, sanitizePath(r.URL), resp.StatusCode)
				}
			}
		}
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(r.Context().Err(), context.Canceled) {
				return
			}
			if isTimeoutError(err) {
				log.Printf("upstream_timeout method=%s path=%s timeout=%s err=%v", r.Method, sanitizePath(r.URL), upstreamTimeout, err)
				writeJSON(w, http.StatusGatewayTimeout, map[string]any{
					"error": map[string]any{
						"message": fmt.Sprintf("上游生图超过 %d 秒仍未完成，请稍后重试或降低尺寸/质量。", int(upstreamTimeout.Seconds())),
						"type":    "upstream_timeout",
						"code":    "upstream_timeout",
					},
				})
				return
			}
			log.Printf("upstream_error method=%s path=%s err=%v", r.Method, sanitizePath(r.URL), err)
			writeProxyError(w, http.StatusBadGateway, "上游代理请求失败")
			return
		}
		if limitedFree && shouldRetryImageRequest(r) && resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices && !hasUsableImageResult(resp.StatusCode, resp.Header, respBody) {
			log.Printf("invalid_upstream_image_result method=%s path=%s upstream_status=%d content_type=%q x_request_id=%q cf_ray=%q server=%q via=%q",
				r.Method, sanitizePath(r.URL), resp.StatusCode, resp.Header.Get("Content-Type"),
				resp.Header.Get("X-Request-Id"), resp.Header.Get("Cf-Ray"), resp.Header.Get("Server"), resp.Header.Get("Via"))
			writeJSON(w, http.StatusBadGateway, map[string]any{
				"error": map[string]any{
					"message": fmt.Sprintf("上游这次没有返回可用图片结果。本次不扣免费次数，请稍后直接重试。（upstream_status=%d, content_type=%q）", resp.StatusCode, resp.Header.Get("Content-Type")),
					"type":    "upstream_error",
					"code":    "invalid_upstream_image_result",
				},
			})
			return
		}

		if limitedFreeReservation != nil && isChargeableLimitedFreeResponse(resp.StatusCode, resp.Header, respBody) {
			limitedFreeChargeable = true
		}

		copyResponseHeaders(w.Header(), resp.Header)
		w.WriteHeader(resp.StatusCode)
		if _, err := w.Write(respBody); err != nil {
			log.Printf("copy_response_error method=%s path=%s err=%v", r.Method, sanitizePath(r.URL), err)
		}
	})
}

func shouldUseGPTFallback(cfg config, limitedFree bool, imageLog imageRequestLog, r *http.Request, resp *http.Response, respBody []byte, upstreamErr error) bool {
	if !limitedFree || cfg.GPTFallbackBase == nil || strings.TrimSpace(cfg.GPTFallbackKey) == "" {
		return false
	}
	if !isGrokImageModel(imageLog.Model) || !isVerifiedGPTFallbackRequest(r, imageLog) {
		return false
	}
	if upstreamErr != nil {
		return !errors.Is(upstreamErr, context.Canceled)
	}
	if resp == nil {
		return true
	}
	switch resp.StatusCode {
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices && !hasUsableImageResult(resp.StatusCode, resp.Header, respBody)
}

func isGrokImageModel(model string) bool {
	switch strings.TrimSpace(strings.ToLower(model)) {
	case "grok-image", "grok-image-edit", "grok-imagine-1.0":
		return true
	default:
		return false
	}
}

func isGPTImageModel(model string) bool {
	return strings.EqualFold(strings.TrimSpace(model), "gpt-image-2")
}

func isVerifiedGPTFallbackRequest(r *http.Request, imageLog imageRequestLog) bool {
	if r == nil || r.URL == nil || r.Method != http.MethodPost || !strings.HasSuffix(r.URL.EscapedPath(), "/images/generations") {
		return false
	}
	if !strings.Contains(strings.ToLower(r.Header.Get("Content-Type")), "application/json") {
		return false
	}
	if imageLog.N != 1 {
		return false
	}
	size := strings.TrimSpace(strings.ToLower(imageLog.Size))
	return size == "" || size == "auto" || size == "1024x1024"
}

func buildGPTFallbackRequest(primary *http.Request, cfg config) (*http.Request, error) {
	if primary == nil || cfg.GPTFallbackBase == nil {
		return nil, fmt.Errorf("GPT fallback 未配置")
	}
	fallbackReq, err := cloneRequestForRetry(primary)
	if err != nil {
		return nil, err
	}
	fallbackReq.URL = buildUpstreamURL(cfg.GPTFallbackBase, primary.URL)
	fallbackReq.Host = ""
	fallbackReq.Header.Set("Authorization", "Bearer "+cfg.GPTFallbackKey)
	fallbackReq.Header.Set("X-Imagination-Space-Fallback", "gpt")
	fallbackReq.Header.Del(limitedFreeHeader)
	fallbackReq.Header.Del(deviceHeader)
	if err := replaceImageModel(fallbackReq, cfg.GPTFallbackModel); err != nil {
		return nil, err
	}
	return fallbackReq, nil
}

func replaceImageModel(req *http.Request, model string) error {
	if req == nil || req.Body == nil {
		return fmt.Errorf("fallback 请求缺少 body")
	}
	model = strings.TrimSpace(model)
	if model == "" {
		return fmt.Errorf("fallback model 为空")
	}
	body, err := io.ReadAll(req.Body)
	if err != nil {
		return err
	}
	_ = req.Body.Close()
	contentType := strings.ToLower(strings.TrimSpace(req.Header.Get("Content-Type")))
	switch {
	case strings.Contains(contentType, "json"):
		var payload map[string]any
		if err := json.Unmarshal(body, &payload); err != nil {
			return fmt.Errorf("解析 JSON fallback 请求失败: %w", err)
		}
		payload["model"] = model
		body, err = json.Marshal(payload)
		if err != nil {
			return err
		}
	case strings.Contains(contentType, "multipart/form-data"):
		body, contentType, err = rewriteMultipartModel(body, contentType, model)
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", contentType)
	default:
		return fmt.Errorf("不支持的 fallback content-type: %q", contentType)
	}
	req.Body = io.NopCloser(bytes.NewReader(body))
	req.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(body)), nil
	}
	req.ContentLength = int64(len(body))
	return nil
}

func rewriteMultipartModel(body []byte, contentType string, model string) ([]byte, string, error) {
	_, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		return nil, "", err
	}
	boundary := strings.TrimSpace(params["boundary"])
	if boundary == "" {
		return nil, "", fmt.Errorf("multipart 缺少 boundary")
	}
	reader := multipart.NewReader(bytes.NewReader(body), boundary)
	var output bytes.Buffer
	writer := multipart.NewWriter(&output)
	modelWritten := false
	for {
		part, err := reader.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, "", err
		}
		header := cloneMIMEHeader(part.Header)
		target, err := writer.CreatePart(header)
		if err != nil {
			_ = part.Close()
			return nil, "", err
		}
		if part.FormName() == "model" {
			if _, err := io.WriteString(target, model); err != nil {
				_ = part.Close()
				return nil, "", err
			}
			modelWritten = true
		} else if _, err := io.Copy(target, part); err != nil {
			_ = part.Close()
			return nil, "", err
		}
		_ = part.Close()
	}
	if !modelWritten {
		if err := writer.WriteField("model", model); err != nil {
			return nil, "", err
		}
	}
	if err := writer.Close(); err != nil {
		return nil, "", err
	}
	return output.Bytes(), writer.FormDataContentType(), nil
}

func cloneMIMEHeader(input textproto.MIMEHeader) textproto.MIMEHeader {
	output := make(textproto.MIMEHeader, len(input))
	for key, values := range input {
		output[key] = append([]string(nil), values...)
	}
	return output
}

func responseStatusCode(resp *http.Response) int {
	if resp == nil {
		return 0
	}
	return resp.StatusCode
}

func errorText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func doUpstreamRequestWithRetry(client *http.Client, req *http.Request, limitedFreeAuthKeys []string) (*http.Response, []byte, error) {
	if client == nil || req == nil {
		return nil, nil, fmt.Errorf("invalid upstream request")
	}
	attempts := 1
	if shouldRetryImageRequest(req) {
		attempts = maxImageRetryCount
	}
	limitedFreeAuthKeys = parseLimitedFreeKeys(strings.Join(limitedFreeAuthKeys, "\n"))
	if len(limitedFreeAuthKeys) > attempts {
		attempts = len(limitedFreeAuthKeys)
	}
	var lastResp *http.Response
	var lastBody []byte
	var lastErr error
	for attempt := 1; attempt <= attempts; attempt++ {
		clonedReq, err := cloneRequestForRetry(req)
		if err != nil {
			return nil, nil, err
		}
		if len(limitedFreeAuthKeys) > 0 {
			keyIndex := (attempt - 1) % len(limitedFreeAuthKeys)
			clonedReq.Header.Set("Authorization", "Bearer "+limitedFreeAuthKeys[keyIndex])
		}
		resp, body, err := doSingleUpstreamRequest(client, clonedReq)
		if err == nil && !shouldRetryUpstreamResponse(clonedReq, resp, body, len(limitedFreeAuthKeys) > 1) {
			return resp, body, nil
		}
		if resp != nil && err == nil {
			lastResp = resp
			lastBody = body
			lastErr = nil
			log.Printf("image_upstream_retry attempt=%d/%d method=%s path=%s status=%d x_request_id=%q cf_ray=%q server=%q via=%q",
				attempt, attempts, clonedReq.Method, sanitizePath(clonedReq.URL), resp.StatusCode,
				resp.Header.Get("X-Request-Id"), resp.Header.Get("Cf-Ray"), resp.Header.Get("Server"), resp.Header.Get("Via"))
		} else if err != nil {
			lastErr = err
			log.Printf("image_upstream_retry attempt=%d/%d method=%s path=%s err=%v", attempt, attempts, clonedReq.Method, sanitizePath(clonedReq.URL), err)
			if errors.Is(err, context.Canceled) || errors.Is(clonedReq.Context().Err(), context.Canceled) {
				return nil, nil, err
			}
			if isTimeoutError(err) && len(limitedFreeAuthKeys) < 2 {
				return nil, nil, err
			}
		}
		if attempt == attempts {
			break
		}
		time.Sleep(imageRetryBackoff(attempt))
	}
	if lastResp != nil {
		return lastResp, lastBody, nil
	}
	return nil, nil, lastErr
}

func isTimeoutError(err error) bool {
	if err == nil {
		return false
	}
	if os.IsTimeout(err) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

func doSingleUpstreamRequest(client *http.Client, req *http.Request) (*http.Response, []byte, error) {
	resp, err := client.Do(req)
	if err != nil {
		return nil, nil, err
	}
	body, readErr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if readErr != nil {
		return nil, nil, readErr
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	return resp, body, nil
}

func cloneRequestForRetry(req *http.Request) (*http.Request, error) {
	cloned := req.Clone(req.Context())
	if req.GetBody != nil {
		body, err := req.GetBody()
		if err != nil {
			return nil, err
		}
		cloned.Body = body
		return cloned, nil
	}
	if req.Body == nil {
		return cloned, nil
	}
	data, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, err
	}
	_ = req.Body.Close()
	req.Body = io.NopCloser(bytes.NewReader(data))
	cloned.Body = io.NopCloser(bytes.NewReader(data))
	cloned.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(data)), nil
	}
	cloned.ContentLength = int64(len(data))
	req.GetBody = cloned.GetBody
	req.ContentLength = cloned.ContentLength
	return cloned, nil
}

func shouldRetryImageRequest(req *http.Request) bool {
	if req == nil || req.URL == nil {
		return false
	}
	if req.Method != http.MethodPost {
		return false
	}
	return strings.Contains(req.URL.EscapedPath(), "/images/")
}

func shouldRetryUpstreamResponse(req *http.Request, resp *http.Response, body []byte, hasLimitedFreeFallbackKey bool) bool {
	if resp == nil {
		return false
	}
	if hasLimitedFreeFallbackKey && isLimitedFreeKeyFailureResponse(resp, body) {
		return true
	}
	if !shouldRetryImageRequest(req) {
		return false
	}
	if resp.StatusCode == http.StatusBadGateway || resp.StatusCode == http.StatusServiceUnavailable || resp.StatusCode == http.StatusGatewayTimeout {
		return true
	}
	if resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices && len(bytes.TrimSpace(body)) == 0 {
		return true
	}
	return false
}

func isLimitedFreeKeyFailureResponse(resp *http.Response, body []byte) bool {
	if resp == nil {
		return false
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return true
	}
	if resp.StatusCode == http.StatusBadGateway || resp.StatusCode == http.StatusServiceUnavailable || resp.StatusCode == http.StatusGatewayTimeout {
		return true
	}
	if resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices && len(bytes.TrimSpace(body)) == 0 {
		return true
	}
	return false
}

var imageRetryBackoff = func(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	return time.Duration(imageRetryBackoffSeconds) * time.Second
}

type allowResult struct {
	Allowed     bool
	Limit       int
	Used        int
	Remaining   int
	Limit4K     int
	Used4K      int
	Remaining4K int
	Reservation *quotaReservation
}

type quotaReservation struct {
	limiter *freeUsageLimiter
	key     string
	day     string
	delta   int
	delta4K int
	once    sync.Once
}

func newFreeUsageLimiter(cfg config) *freeUsageLimiter {
	limiter := &freeUsageLimiter{
		records:      map[string]usageRecord{},
		dailyMax:     cfg.LimitedFreeDailyMax,
		grokDailyMax: cfg.LimitedFreeGrokDailyMax,
		daily4KMax:   cfg.LimitedFreeDaily4KMax,
		salt:         cfg.RateLimitSalt,
		storePath:    cfg.RateLimitStorePath,
		now:          time.Now,
	}
	if limiter.dailyMax < 1 {
		limiter.dailyMax = defaultDailyLimit
	}
	if limiter.grokDailyMax < 1 {
		limiter.grokDailyMax = defaultGrokDailyLimit
	}
	if limiter.daily4KMax < 1 {
		limiter.daily4KMax = defaultDaily4KLimit
	}
	if limiter.salt == "" {
		limiter.salt = cfg.LimitedFreeKey
	}
	if limiter.storePath == "" {
		limiter.storePath = filepath.Join(os.TempDir(), "imagination-space-limited-free-usage.json")
	}
	limiter.load()
	return limiter
}

func (l *freeUsageLimiter) Reserve(r *http.Request, cost usageCost) allowResult {
	if cost.Total < 1 {
		cost.Total = 1
	}
	if cost.Output < 1 {
		cost.Output = 1
	}
	if cost.FourK < 0 {
		cost.FourK = 0
	}
	if cost.FourK > cost.Total {
		cost.FourK = cost.Total
	}
	cost.Channel = normalizeImageQuotaChannel(cost.Channel)
	dailyMax := l.dailyLimitForChannel(cost.Channel)
	today := l.now().In(time.Local).Format("2006-01-02")
	key := l.deviceKey(r, today, cost.Channel)

	l.mu.Lock()
	defer l.mu.Unlock()

	record := l.records[key]
	if record.Day != today {
		record = usageRecord{Day: today}
	}
	if record.Count+cost.Total > dailyMax || record.Count4K+cost.FourK > l.daily4KMax {
		return allowResult{
			Allowed:     false,
			Limit:       dailyMax,
			Used:        record.Count,
			Remaining:   maxInt(0, dailyMax-record.Count),
			Limit4K:     l.daily4KMax,
			Used4K:      record.Count4K,
			Remaining4K: maxInt(0, l.daily4KMax-record.Count4K),
		}
	}
	record.Count += cost.Total
	record.Count4K += cost.FourK
	l.records[key] = record
	l.saveLocked()
	return allowResult{
		Allowed:     true,
		Limit:       dailyMax,
		Used:        record.Count,
		Remaining:   maxInt(0, dailyMax-record.Count),
		Limit4K:     l.daily4KMax,
		Used4K:      record.Count4K,
		Remaining4K: maxInt(0, l.daily4KMax-record.Count4K),
		Reservation: &quotaReservation{limiter: l, key: key, day: today, delta: cost.Total, delta4K: cost.FourK},
	}
}

func (l *freeUsageLimiter) Snapshot(r *http.Request) usageSnapshot {
	today := l.now().In(time.Local).Format("2006-01-02")
	channel := quotaChannelFromRequest(r)
	dailyMax := l.dailyLimitForChannel(channel)
	key := l.deviceKey(r, today, channel)

	l.mu.Lock()
	defer l.mu.Unlock()

	record := l.records[key]
	if record.Day != today {
		record = usageRecord{Day: today}
	}
	return usageSnapshot{
		Day:         today,
		Channel:     channel,
		Limit:       dailyMax,
		Used:        record.Count,
		Remaining:   maxInt(0, dailyMax-record.Count),
		Limit4K:     l.daily4KMax,
		Used4K:      record.Count4K,
		Remaining4K: maxInt(0, l.daily4KMax-record.Count4K),
	}
}

func (l *freeUsageLimiter) dailyLimitForChannel(channel string) int {
	if normalizeImageQuotaChannel(channel) == "grok" {
		return l.grokDailyMax
	}
	return l.dailyMax
}

func (r *quotaReservation) Rollback() {
	if r == nil || r.limiter == nil {
		return
	}
	r.once.Do(func() {
		l := r.limiter
		l.mu.Lock()
		defer l.mu.Unlock()

		record := l.records[r.key]
		if record.Day != r.day {
			return
		}
		record.Count = maxInt(0, record.Count-r.delta)
		record.Count4K = maxInt(0, record.Count4K-r.delta4K)
		if record.Count == 0 && record.Count4K == 0 {
			delete(l.records, r.key)
		} else {
			l.records[r.key] = record
		}
		l.saveLocked()
	})
}

func (l *freeUsageLimiter) deviceKey(r *http.Request, today string, channel string) string {
	parts := []string{
		"v2",
		today,
		normalizeImageQuotaChannel(channel),
		l.salt,
		clientIP(r),
		strings.TrimSpace(r.UserAgent()),
		strings.TrimSpace(r.Header.Get("Accept-Language")),
		strings.TrimSpace(r.Header.Get(deviceHeader)),
	}
	sum := sha256.Sum256([]byte(strings.Join(parts, "\n")))
	return hex.EncodeToString(sum[:])
}

func (l *freeUsageLimiter) load() {
	if l.storePath == "" {
		return
	}
	data, err := os.ReadFile(l.storePath)
	if err != nil {
		return
	}
	var records map[string]usageRecord
	if err := json.Unmarshal(data, &records); err != nil {
		log.Printf("rate_limit_store_load_error err=%v", err)
		return
	}
	if records != nil {
		l.records = records
	}
}

func (l *freeUsageLimiter) saveLocked() {
	if l.storePath == "" {
		return
	}
	if err := os.MkdirAll(filepath.Dir(l.storePath), 0o755); err != nil {
		log.Printf("rate_limit_store_mkdir_error err=%v", err)
		return
	}
	data, err := json.Marshal(l.records)
	if err != nil {
		log.Printf("rate_limit_store_marshal_error err=%v", err)
		return
	}
	tmp := l.storePath + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		log.Printf("rate_limit_store_write_error err=%v", err)
		return
	}
	if err := os.Rename(tmp, l.storePath); err != nil {
		log.Printf("rate_limit_store_rename_error err=%v", err)
		return
	}
}

type limitedFreeRouteError struct{}

func (limitedFreeRouteError) Error() string {
	return "limited free endpoint not allowed"
}

func readLimitedFreeRouteCost(r *http.Request) (usageCost, []byte, error) {
	path := r.URL.EscapedPath()
	if r.Method == http.MethodGet && strings.HasSuffix(path, "/v1/limited-free/quota") {
		return usageCost{}, nil, nil
	}
	if r.Method == http.MethodGet && (strings.HasSuffix(path, "/v1/models") || strings.HasSuffix(path, "/models")) {
		return usageCost{}, nil, nil
	}
	if r.Method != http.MethodPost || !strings.Contains(path, "/images/") {
		return usageCost{}, nil, limitedFreeRouteError{}
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return usageCost{}, nil, err
	}
	contentType := strings.ToLower(r.Header.Get("Content-Type"))
	if strings.Contains(contentType, "multipart/form-data") {
		return parseMultipartImageCost(body, contentType), body, nil
	}
	if contentType != "" && !strings.Contains(contentType, "json") {
		return usageCost{Total: 1, Output: 1, Channel: defaultImageQuotaChannel}, body, nil
	}
	var payload struct {
		Model string `json:"model"`
		N     any    `json:"n"`
		Size  string `json:"size"`
	}
	if len(strings.TrimSpace(string(body))) > 0 {
		if err := json.Unmarshal(body, &payload); err != nil {
			return usageCost{}, body, err
		}
	}
	total := parseImageCount(payload.N)
	fourK := 0
	if is4KSize(payload.Size) {
		fourK = total
	}
	return usageCost{Total: total, Output: total, FourK: fourK, Channel: imageQuotaChannelFromModel(payload.Model), Model: payload.Model}, body, nil
}

func parseMultipartImageCost(body []byte, contentType string) usageCost {
	_, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		return usageCost{Total: 1, Output: 1, Channel: defaultImageQuotaChannel}
	}
	boundary := strings.TrimSpace(params["boundary"])
	if boundary == "" {
		return usageCost{Total: 1, Output: 1, Channel: defaultImageQuotaChannel}
	}
	reader := multipart.NewReader(bytes.NewReader(body), boundary)
	output := 1
	inputImages := 0
	size := ""
	model := ""
	for {
		part, err := reader.NextPart()
		if errors.Is(err, io.EOF) {
			total := inputImages + output
			if total < 1 {
				total = 1
			}
			fourK := 0
			if is4KSize(size) {
				fourK = total
			}
			return usageCost{Total: total, Output: output, FourK: fourK, Channel: imageQuotaChannelFromModel(model), Model: model}
		}
		if err != nil {
			return usageCost{Total: 1, Output: 1, Channel: defaultImageQuotaChannel}
		}
		name := part.FormName()
		if isMultipartImageField(name) {
			inputImages++
			_, _ = io.Copy(io.Discard, part)
			_ = part.Close()
			continue
		}
		if name != "n" && name != "size" && name != "model" {
			_, _ = io.Copy(io.Discard, part)
			_ = part.Close()
			continue
		}
		data, err := io.ReadAll(io.LimitReader(part, 64))
		_ = part.Close()
		if err != nil {
			return usageCost{Total: 1, Output: 1, Channel: defaultImageQuotaChannel}
		}
		if name == "n" {
			output = parseImageCount(string(data))
			continue
		}
		if name == "model" {
			model = string(data)
			continue
		}
		size = string(data)
	}
}

const defaultImageQuotaChannel = "gpt"

func quotaChannelFromRequest(r *http.Request) string {
	if r == nil {
		return defaultImageQuotaChannel
	}
	return imageQuotaChannelFromModel(r.URL.Query().Get("model"))
}

func imageQuotaChannelFromModel(model string) string {
	model = strings.ToLower(strings.TrimSpace(model))
	if strings.HasPrefix(model, "grok-") || strings.Contains(model, "grok") {
		return "grok"
	}
	return defaultImageQuotaChannel
}

func normalizeImageQuotaChannel(channel string) string {
	channel = strings.ToLower(strings.TrimSpace(channel))
	if channel == "grok" {
		return "grok"
	}
	return defaultImageQuotaChannel
}

func isMultipartImageField(name string) bool {
	name = strings.TrimSpace(strings.ToLower(name))
	return name == "image" || name == "image[]" || name == "images" || name == "images[]"
}

func is4KSize(raw string) bool {
	raw = strings.TrimSpace(strings.ToLower(raw))
	if raw == "" {
		return false
	}
	parts := strings.FieldsFunc(raw, func(r rune) bool {
		return r == 'x' || r == '×' || r == 'X'
	})
	if len(parts) != 2 {
		return false
	}
	width, err := strconv.Atoi(strings.TrimSpace(parts[0]))
	if err != nil || width < 1 {
		return false
	}
	height, err := strconv.Atoi(strings.TrimSpace(parts[1]))
	if err != nil || height < 1 {
		return false
	}
	return width*height >= fourKPixelThreshold
}

func parseImageCount(value any) int {
	switch v := value.(type) {
	case float64:
		if v >= 1 {
			return int(v)
		}
	case string:
		parsed, err := strconv.Atoi(strings.TrimSpace(v))
		if err == nil && parsed >= 1 {
			return parsed
		}
	}
	return 1
}

func isChargeableLimitedFreeResponse(status int, headers http.Header, body []byte) bool {
	return hasUsableImageResult(status, headers, body)
}

func hasUsableImageResult(status int, _ http.Header, body []byte) bool {
	if status < http.StatusOK || status >= http.StatusMultipleChoices {
		return false
	}
	var payload struct {
		Data []struct {
			B64JSON string `json:"b64_json"`
			URL     string `json:"url"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return false
	}
	for _, item := range payload.Data {
		if hasUsableBase64Image(item.B64JSON) || hasUsableImageURL(item.URL) {
			return true
		}
	}
	return false
}

func hasUsableBase64Image(value string) bool {
	value = strings.TrimSpace(value)
	if value == "" {
		return false
	}
	if decoded, err := base64.StdEncoding.DecodeString(value); err == nil && len(decoded) > 0 {
		return true
	}
	decoded, err := base64.RawStdEncoding.DecodeString(value)
	return err == nil && len(decoded) > 0
}

func hasUsableImageURL(value string) bool {
	parsed, err := url.Parse(strings.TrimSpace(value))
	if err != nil {
		return false
	}
	return (parsed.Scheme == "https" || parsed.Scheme == "http") && parsed.Host != ""
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func clientIP(r *http.Request) string {
	for _, header := range []string{"CF-Connecting-IP", "X-Real-IP"} {
		if value := strings.TrimSpace(r.Header.Get(header)); value != "" {
			return value
		}
	}
	if xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); xff != "" {
		if first := strings.TrimSpace(strings.Split(xff, ",")[0]); first != "" {
			return first
		}
	}
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return strings.TrimSpace(r.RemoteAddr)
}

func buildUpstreamURL(base *url.URL, input *url.URL) *url.URL {
	out := *base
	path := input.EscapedPath()
	path = strings.TrimPrefix(path, "/api-proxy")
	path = strings.TrimPrefix(path, "/image/api-proxy")
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	basePath := strings.TrimRight(base.EscapedPath(), "/")
	if basePath != "" && basePath != "." {
		out.Path = basePath + path
	} else {
		out.Path = path
	}
	out.RawQuery = input.RawQuery
	out.ForceQuery = input.ForceQuery
	return &out
}

func isLimitedFreeRequest(r *http.Request) bool {
	mode := strings.EqualFold(strings.TrimSpace(r.Header.Get(limitedFreeHeader)), limitedFreeValue)
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	bearer := strings.TrimSpace(strings.TrimPrefix(auth, "Bearer"))
	return mode || bearer == limitedFreeSentinel
}

func isLimitedFreeQuotaRequest(r *http.Request) bool {
	if r == nil || r.Method != http.MethodGet {
		return false
	}
	path := r.URL.EscapedPath()
	return strings.HasSuffix(path, "/v1/limited-free/quota")
}

func copyRequestHeaders(dst, src http.Header) {
	for key, values := range src {
		canonical := http.CanonicalHeaderKey(key)
		if _, blocked := hopByHopHeaders[canonical]; blocked {
			continue
		}
		dst.Del(canonical)
		for _, value := range values {
			dst.Add(canonical, value)
		}
	}
}

func copyResponseHeaders(dst, src http.Header) {
	for key, values := range src {
		canonical := http.CanonicalHeaderKey(key)
		if _, blocked := hopByHopHeaders[canonical]; blocked {
			continue
		}
		dst.Del(canonical)
		for _, value := range values {
			dst.Add(canonical, value)
		}
	}
}

func setForwardedHeaders(outReq *http.Request, inReq *http.Request) {
	if host, _, err := net.SplitHostPort(inReq.RemoteAddr); err == nil && host != "" {
		prior := outReq.Header.Get("X-Forwarded-For")
		if prior != "" {
			outReq.Header.Set("X-Forwarded-For", prior+", "+host)
		} else {
			outReq.Header.Set("X-Forwarded-For", host)
		}
	}
	outReq.Header.Set("X-Forwarded-Proto", schemeFromRequest(inReq))
	outReq.Header.Set("X-Forwarded-Host", inReq.Host)
}

func schemeFromRequest(r *http.Request) string {
	if proto := strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")); proto != "" {
		return proto
	}
	if r.TLS != nil {
		return "https"
	}
	return "http"
}

type imageRequestLog struct {
	Prompt    string
	Model     string
	Size      string
	N         int
	HasParams bool
}

func capturePromptLog(r *http.Request) (io.Reader, string) {
	reader, imageLog := captureImageRequestLog(r)
	return reader, imageLog.Prompt
}

func captureImageRequestLog(r *http.Request) (io.Reader, imageRequestLog) {
	if r == nil || r.Body == nil || r.Method != http.MethodPost || !strings.Contains(r.URL.EscapedPath(), "/images/") {
		if r != nil {
			return r.Body, imageRequestLog{}
		}
		return nil, imageRequestLog{}
	}

	contentType := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Type")))
	if strings.Contains(contentType, "json") {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return r.Body, imageRequestLog{}
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		return bytes.NewReader(body), extractJSONImageRequestLog(body)
	}

	if strings.Contains(contentType, "multipart/form-data") {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return r.Body, imageRequestLog{}
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		return bytes.NewReader(body), extractMultipartImageRequestLog(body, contentType)
	}

	return r.Body, imageRequestLog{}
}

func extractJSONPrompt(body []byte) string {
	return extractJSONImageRequestLog(body).Prompt
}

func extractJSONImageRequestLog(body []byte) imageRequestLog {
	var payload map[string]any
	if len(bytes.TrimSpace(body)) == 0 {
		return imageRequestLog{}
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return imageRequestLog{}
	}
	logFields := imageRequestLog{N: 1}
	if prompt, ok := payload["prompt"].(string); ok {
		logFields.Prompt = normalizePromptLogValue(prompt)
	} else if input, ok := payload["input"].(string); ok {
		logFields.Prompt = normalizePromptLogValue(input)
	}
	if model, ok := payload["model"].(string); ok {
		logFields.Model = strings.TrimSpace(model)
	}
	if size, ok := payload["size"].(string); ok {
		logFields.Size = strings.TrimSpace(size)
	}
	logFields.N = parseImageCount(payload["n"])
	logFields.HasParams = logFields.Model != "" || logFields.Size != "" || payload["n"] != nil
	return logFields
}

func extractMultipartPrompt(body []byte, contentType string) string {
	return extractMultipartImageRequestLog(body, contentType).Prompt
}

func extractMultipartImageRequestLog(body []byte, contentType string) imageRequestLog {
	_, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		return imageRequestLog{}
	}
	boundary := strings.TrimSpace(params["boundary"])
	if boundary == "" {
		return imageRequestLog{}
	}
	reader := multipart.NewReader(bytes.NewReader(body), boundary)
	logFields := imageRequestLog{N: 1}
	for {
		part, err := reader.NextPart()
		if errors.Is(err, io.EOF) {
			logFields.HasParams = logFields.Model != "" || logFields.Size != ""
			return logFields
		}
		if err != nil {
			return imageRequestLog{}
		}
		name := part.FormName()
		if name != "prompt" && name != "model" && name != "size" && name != "n" {
			_, _ = io.Copy(io.Discard, part)
			_ = part.Close()
			continue
		}
		data, err := io.ReadAll(io.LimitReader(part, 8192))
		_ = part.Close()
		if err != nil {
			return imageRequestLog{}
		}
		value := strings.TrimSpace(string(data))
		switch name {
		case "prompt":
			logFields.Prompt = normalizePromptLogValue(value)
		case "model":
			logFields.Model = value
		case "size":
			logFields.Size = value
		case "n":
			logFields.N = parseImageCount(value)
			logFields.HasParams = true
		}
	}
}

func normalizePromptLogValue(prompt string) string {
	prompt = strings.TrimSpace(prompt)
	if prompt == "" {
		return ""
	}
	prompt = strings.ReplaceAll(prompt, "\r", " ")
	prompt = strings.ReplaceAll(prompt, "\n", " ")
	prompt = strings.Join(strings.Fields(prompt), " ")
	const maxPromptLogLen = 500
	if len(prompt) > maxPromptLogLen {
		return prompt[:maxPromptLogLen] + "...(truncated)"
	}
	return prompt
}

func clientTraceID(r *http.Request) string {
	if r == nil {
		return ""
	}
	return strings.TrimSpace(r.Header.Get("X-Client-Trace-Id"))
}

func writeProxyError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]any{"error": map[string]any{"message": message}})
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func sanitizePath(u *url.URL) string {
	if u == nil {
		return ""
	}
	return u.EscapedPath()
}
