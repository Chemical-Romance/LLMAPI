package api

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"llm-api/internal/config"
	"llm-api/internal/domain"
	"llm-api/internal/route"
	"llm-api/internal/store"
	"llm-api/internal/upstream"
)

const (
	maxAttempts          = 8
	maxTransientRetries  = 4
	transientBackoffBase = time.Second
	maxRequestBody       = 32 << 20 // 32MB
	maxUpstreamErrLen    = 1024
)

// withTransientRetry retries fn on the same target when the upstream reports a
// temporary model-loading condition (e.g. Ark 500 ModelLoading), backing off
// exponentially. The quota reservation stays in place across retries; the
// caller releases it if the final attempt still fails.
func withTransientRetry(ctx context.Context, fn func() error) error {
	var err error
	for i := 0; ; i++ {
		err = fn()
		if err == nil || ctx.Err() != nil || !upstream.IsTransientError(err) || i >= maxTransientRetries {
			return err
		}
		delay := transientBackoffBase << i
		log.Printf("[gateway] upstream transient error, retry %d/%d in %s: %v", i+1, maxTransientRetries, delay, err)
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return err
		case <-timer.C:
		}
	}
}

// hopHeaders are connection-specific headers that a proxy must not forward.
var hopHeaders = map[string]bool{
	"Connection":          true,
	"Keep-Alive":          true,
	"Proxy-Authenticate":  true,
	"Proxy-Authorization": true,
	"Te":                  true,
	"Trailer":             true,
	"Transfer-Encoding":   true,
	"Upgrade":             true,
}

// copyHeaders forwards end-to-end response headers, skipping hop-by-hop headers
// and Content-Length (which the caller sets explicitly).
func copyHeaders(dst, src http.Header) {
	for k, vs := range src {
		if hopHeaders[k] || k == "Content-Length" {
			continue
		}
		for _, v := range vs {
			dst.Add(k, v)
		}
	}
}

type chatMeta struct {
	Model  string `json:"model"`
	Stream bool   `json:"stream"`
}

type imagesMeta struct {
	Model string `json:"model"`
	N     int64  `json:"n"`
}

type contentsMeta struct {
	Model   string          `json:"model"`
	Content json.RawMessage `json:"content"`
}

type Gateway struct {
	cfg    *config.Config
	st     *store.Store
	engine *route.Engine
	up     *upstream.Client
	logs   *logWorker
}

func NewGateway(cfg *config.Config, st *store.Store, engine *route.Engine) *Gateway {
	return &Gateway{
		cfg:    cfg,
		st:     st,
		engine: engine,
		up:     upstream.NewClient(120 * time.Second),
		logs:   newLogWorker(context.Background(), st),
	}
}

// ---------- public routing ----------

// Register wires the public OpenAI-compatible endpoints.
func (g *Gateway) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/models", g.handleModels)
	mux.HandleFunc("POST /v1/chat/completions", g.handleChat)
	mux.HandleFunc("POST /v1/images/generations", g.handleImages)
	mux.HandleFunc("POST /v1/contents/generations", g.handleContentsGenerations)
}

// authenticate validates the caller's Bearer API key and returns its token
// together with the owning user's display name (for request logs).
func (g *Gateway) authenticate(w http.ResponseWriter, r *http.Request) (*domain.Token, string, bool) {
	key := bearerToken(r)
	if key == "" {
		unauthorized(w, "missing API key. use Authorization: Bearer <your-key>")
		return nil, "", false
	}
	tok, err := g.st.GetTokenByKey(r.Context(), key)
	if err != nil {
		unauthorized(w, "invalid API key")
		return nil, "", false
	}
	if !tok.Enabled {
		unauthorized(w, "API key is disabled")
		return nil, "", false
	}
	u, err := g.st.GetUser(r.Context(), tok.UserID)
	if err != nil || u == nil || !u.Enabled {
		unauthorized(w, "user is disabled")
		return nil, "", false
	}
	g.st.TouchToken(r.Context(), tok.ID)
	return tok, u.Name, true
}

func (g *Gateway) handleModels(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := g.authenticate(w, r); !ok {
		return
	}
	vms, err := g.st.ListVirtualModels(r.Context())
	if err != nil {
		openAIError(w, http.StatusInternalServerError, "server_error", "", "failed to list models")
		return
	}
	data := make([]map[string]any, 0, len(vms))
	for _, vm := range vms {
		if !vm.Enabled {
			continue
		}
		data = append(data, map[string]any{"id": vm.Name, "object": "model", "owned_by": "llm-api"})
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data})
}

// ---------- chat completions ----------

func (g *Gateway) handleChat(w http.ResponseWriter, r *http.Request) {
	tok, userName, ok := g.authenticate(w, r)
	if !ok {
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBody))
	if err != nil {
		openAIError(w, http.StatusBadRequest, "invalid_request_error", "", "failed to read request body")
		return
	}
	var meta chatMeta
	if err := json.Unmarshal(body, &meta); err != nil {
		openAIError(w, http.StatusBadRequest, "invalid_request_error", "", "invalid JSON body: "+err.Error())
		return
	}
	if meta.Model == "" {
		openAIError(w, http.StatusBadRequest, "invalid_request_error", "", "model is required")
		return
	}
	var bmap map[string]any
	_ = json.Unmarshal(body, &bmap)
	maxTokens := extractMaxTokens(bmap)
	thinking := extractThinkingMode(bmap)

	ctx := r.Context()
	excluded := map[string]bool{}
	attempts := 0
	var lastErrStr string
	var callerErr error
	var audioBody []byte
	var audioMeta *contentsMeta
	var audioConvErr error
	audioConverted := false
	clientGone := false
	start := time.Now()

	for attempts < maxAttempts {
		attempts++
		tgt, _, err := g.engine.Pick(ctx, meta.Model, maxTokens, 1, int64(g.cfg.DefaultReserveTokens()), excluded)
		if err != nil {
			// Keep the real upstream failure from earlier attempts; the final
			// Pick error only says remaining candidates were already tried.
			if lastErrStr == "" {
				lastErrStr = err.Error()
			}
			break
		}
		if isAudioTarget(tgt) {
			if !audioConverted {
				audioConverted = true
				audioBody, audioMeta, audioConvErr = buildAudioRequest(body)
			}
			if audioConvErr != nil {
				err = upstream.NewCallerError("%v", audioConvErr)
			} else {
				err = withTransientRetry(ctx, func() error {
					return g.tryContents(ctx, w, tok, userName, audioBody, *audioMeta, tgt)
				})
			}
		} else {
			err = withTransientRetry(ctx, func() error {
				return g.tryChat(ctx, w, tok, userName, meta, body, thinking, tgt)
			})
		}
		if err == nil {
			_ = g.st.SetQuotaStatus(context.WithoutCancel(ctx), tgt.QuotaID, domain.QuotaStatusOK, "")
			return
		}
		// refund reservation on every failure path
		if rerr := g.st.Release(context.WithoutCancel(ctx), tgt.QuotaID, tgt.Reserved); rerr != nil {
			log.Printf("[gateway] release failed: %v", rerr)
		}
		if ctx.Err() != nil {
			// client disconnected mid-request; not a channel failure — do not
			// mark the candidate unavailable and do not fail over.
			clientGone = true
			lastErrStr = "client disconnected"
			break
		}
		if upstream.IsCallerError(err) {
			// The request itself is invalid (bad params, unsupported modality,
			// ...). This is the caller's problem: return the upstream error
			// without taking the channel out of rotation or failing over.
			callerErr = err
			lastErrStr = err.Error()
			break
		}
		// failover: mark unavailable and try the next candidate
		_ = g.st.SetQuotaStatus(context.WithoutCancel(ctx), tgt.QuotaID, domain.QuotaStatusUnavailable, err.Error())
		lastErrStr = err.Error()
		excluded[tgt.Channel.ID.Hex()+"|"+tgt.ActualModel] = true
	}
	if callerErr != nil {
		g.logs.submit(&domain.RequestLog{
			UserID: tok.UserID, UserName: userName, TokenID: tok.ID, TokenName: tok.Name, Endpoint: "/v1/chat/completions",
			VirtualModel: meta.Model, Thinking: thinking, Status: "error", Error: lastErrStr,
			LatencyMs: time.Since(start).Milliseconds(), CreatedAt: time.Now().UTC(),
		})
		log.Printf("[chat] CALLER %s model=%s err=%s", tok.Name, meta.Model, lastErrStr)
		writeCallerUpstreamError(w, callerErr)
		return
	}
	if clientGone {
		g.logs.submit(&domain.RequestLog{
			UserID: tok.UserID, UserName: userName, TokenID: tok.ID, TokenName: tok.Name, Endpoint: "/v1/chat/completions",
			VirtualModel: meta.Model, Thinking: thinking, Status: "error", Error: "client disconnected",
			LatencyMs: time.Since(start).Milliseconds(), CreatedAt: time.Now().UTC(),
		})
		log.Printf("[chat] client disconnected %s model=%s", tok.Name, meta.Model)
		return
	}
	if lastErrStr == "" {
		lastErrStr = "all channels unavailable"
	}
	finalErr := fmt.Sprintf("no available channel could serve this request: %s", lastErrStr)
	g.logs.submit(&domain.RequestLog{
		UserID: tok.UserID, UserName: userName, TokenID: tok.ID, TokenName: tok.Name, Endpoint: "/v1/chat/completions",
		VirtualModel: meta.Model, Thinking: thinking, Status: "error", Error: finalErr,
		LatencyMs: time.Since(start).Milliseconds(), CreatedAt: time.Now().UTC(),
	})
	log.Printf("[chat] FAIL %s model=%s err=%s", tok.Name, meta.Model, finalErr)
	openAIError(w, http.StatusServiceUnavailable, "api_error", "no_channel_available", finalErr)
}

// tryChat performs one upstream attempt. On success it writes the response and
// returns nil. A non-nil error means nothing was written to the client yet, so
// the caller may safely fail over to another candidate.
func (g *Gateway) tryChat(ctx context.Context, w http.ResponseWriter, tok *domain.Token, userName string, meta chatMeta, body []byte, thinking string, tgt *route.Target) error {
	start := time.Now()
	reqBody, err := upstream.RewriteModel(body, tgt.ActualModel)
	if err != nil {
		return upstream.NewCallerError("bad request body: %v", err)
	}
	if meta.Stream {
		reqBody, err = upstream.EnsureStreamUsageOption(reqBody)
		if err != nil {
			return upstream.NewCallerError("bad request body: %v", err)
		}
	}
	resp, err := g.up.Do(ctx, tgt.Channel, tgt.Key.Key, "/chat/completions", reqBody)
	if err != nil {
		return fmt.Errorf("channel %s: %v", tgt.Channel.Name, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		eb, _ := io.ReadAll(io.LimitReader(resp.Body, maxUpstreamErrLen))
		return &upstream.HTTPError{
			Channel:    tgt.Channel.Name,
			StatusCode: resp.StatusCode,
			Status:     resp.Status,
			Body:       strings.TrimSpace(string(eb)),
		}
	}

	if meta.Stream {
		return g.streamChat(ctx, w, resp, tok, userName, tgt, body, thinking, meta.Model)
	}

	out, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("channel %s: read response: %v", tgt.Channel.Name, err)
	}
	usage := upstream.ParseChatUsage(out)
	promptEst := upstream.EstimatePromptTokens(body)
	actual, pt, ct, tt := g.settleChat(tgt, usage, promptEst, "")
	// WithoutCancel: settle even if the client disconnected after the upstream
	// response arrived, so the reservation never leaks.
	g.settle(context.WithoutCancel(ctx), tgt, actual, tok, userName, "/v1/chat/completions", meta.Model, tgt.ActualModel, thinking, pt, ct, tt, 0, 0, 0, "success", "", time.Since(start).Milliseconds())

	copyHeaders(w.Header(), resp.Header)
	w.Header().Set("Content-Length", strconv.Itoa(len(out)))
	w.WriteHeader(resp.StatusCode)
	w.Write(out)
	return nil
}

// streamChat forwards an SSE stream verbatim and settles quota from the final
// usage chunk (or a heuristic estimate).
func (g *Gateway) streamChat(ctx context.Context, w http.ResponseWriter, resp *http.Response, tok *domain.Token, userName string, tgt *route.Target, body []byte, thinking string, virtualModel string) error {
	flusher, _ := w.(http.Flusher)
	reader := bufio.NewReader(resp.Body)
	var usage upstream.Usage
	var completionText strings.Builder
	start := time.Now()

	// Settle exactly once, even if the stream panics or the client disconnects.
	// A non-cancelable context is used so a dropped client cannot leak the
	// reservation (the request context is already canceled at that point).
	defer func() {
		if r := recover(); r != nil {
			log.Printf("[gateway] stream panic: %v", r)
		}
		promptEst := upstream.EstimatePromptTokens(body)
		actual, pt, ct, tt := g.settleChat(tgt, usage, promptEst, completionText.String())
		g.settle(context.WithoutCancel(ctx), tgt, actual, tok, userName, "/v1/chat/completions", virtualModel, tgt.ActualModel, thinking, pt, ct, tt, 0, 0, 0, "success", "", time.Since(start).Milliseconds())
	}()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(resp.StatusCode)

	for {
		line, err := reader.ReadString('\n')
		if len(line) > 0 {
			if _, werr := w.Write([]byte(line)); werr != nil {
				// client went away; stop forwarding but still settle
				break
			}
			if flusher != nil {
				flusher.Flush()
			}
			if strings.HasPrefix(line, "data: ") {
				data := strings.TrimSpace(strings.TrimPrefix(line, "data: "))
				if data == "[DONE]" {
					break
				}
				var chunk struct {
					Usage *struct {
						PromptTokens     int64 `json:"prompt_tokens"`
						CompletionTokens int64 `json:"completion_tokens"`
						TotalTokens      int64 `json:"total_tokens"`
					} `json:"usage"`
					Choices []struct {
						Delta struct {
							Content *string `json:"content"`
						} `json:"delta"`
					} `json:"choices"`
				}
				if err := json.Unmarshal([]byte(data), &chunk); err == nil {
					if chunk.Usage != nil {
						usage = upstream.Usage{
							PromptTokens:     chunk.Usage.PromptTokens,
							CompletionTokens: chunk.Usage.CompletionTokens,
							TotalTokens:      chunk.Usage.TotalTokens,
						}
					}
					for _, c := range chunk.Choices {
						if c.Delta.Content != nil {
							completionText.WriteString(*c.Delta.Content)
						}
					}
				}
			}
		}
		if err != nil {
			break
		}
	}
	return nil
}

// settleChat computes the real quota consumption for a chat attempt.
func (g *Gateway) settleChat(tgt *route.Target, usage upstream.Usage, promptEst int64, completionText string) (actual float64, pt, ct, tt int64) {
	if tgt.Mode == domain.ModeCalls {
		return tgt.Reserved, 0, 0, 0 // one call consumed
	}
	pt, ct, tt = usage.PromptTokens, usage.CompletionTokens, usage.TotalTokens
	if tt == 0 {
		pt = promptEst
		ct = upstream.EstimateCompletionTokens(completionText)
		tt = pt + ct
	}
	mult := tgt.Multiplier
	if mult <= 0 {
		mult = 1
	}
	actual = float64(tt) * mult
	return actual, pt, ct, tt
}

// settle persists consumption: confirm the reservation and write a request log.
func (g *Gateway) settle(ctx context.Context, tgt *route.Target, actual float64, tok *domain.Token, userName, endpoint, virtualModel, actualModel, thinking string, pt, ct, tt int64, images, audios int, audioMs int64, status, errMsg string, latencyMs int64) {
	// Billing must not be canceled by a client disconnect.
	if err := g.st.Confirm(context.WithoutCancel(ctx), tgt.QuotaID, tgt.Reserved, actual); err != nil {
		log.Printf("[settle] confirm failed for quota %s: %v", tgt.QuotaID.Hex(), err)
	}
	now := time.Now().UTC()
	g.logs.submit(&domain.RequestLog{
		UserID: tok.UserID, UserName: userName, Endpoint: endpoint,
		TokenID:          tok.ID,
		TokenName:        tok.Name,
		VirtualModel:     virtualModel,
		ChannelID:        tgt.Channel.ID,
		ChannelName:      tgt.Channel.Name,
		ActualModel:      actualModel,
		Mode:             tgt.Mode,
		Thinking:         thinking,
		PromptTokens:     pt,
		CompletionTokens: ct,
		TotalTokens:      tt,
		Images:           images,
		Audios:           audios,
		AudioMs:          audioMs,
		Charge:           actual,
		Status:           status,
		Error:            errMsg,
		LatencyMs:        latencyMs,
		CreatedAt:        now,
	})
}

// ---------- images ----------

func (g *Gateway) handleImages(w http.ResponseWriter, r *http.Request) {
	tok, userName, ok := g.authenticate(w, r)
	if !ok {
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBody))
	if err != nil {
		openAIError(w, http.StatusBadRequest, "invalid_request_error", "", "failed to read request body")
		return
	}
	var meta imagesMeta
	if err := json.Unmarshal(body, &meta); err != nil {
		openAIError(w, http.StatusBadRequest, "invalid_request_error", "", "invalid JSON body: "+err.Error())
		return
	}
	if meta.Model == "" {
		openAIError(w, http.StatusBadRequest, "invalid_request_error", "", "model is required")
		return
	}
	if meta.N <= 0 {
		meta.N = 1
	}

	ctx := r.Context()
	excluded := map[string]bool{}
	attempts := 0
	var lastErrStr string
	var callerErr error
	clientGone := false
	start := time.Now()

	for attempts < maxAttempts {
		attempts++
		tgt, _, err := g.engine.Pick(ctx, meta.Model, 0, meta.N, int64(g.cfg.DefaultReserveTokens()), excluded)
		if err != nil {
			// Keep the real upstream failure from earlier attempts; the final
			// Pick error only says remaining candidates were already tried.
			if lastErrStr == "" {
				lastErrStr = err.Error()
			}
			break
		}
		err = withTransientRetry(ctx, func() error {
			return g.tryImages(ctx, w, tok, userName, body, meta, tgt)
		})
		if err == nil {
			_ = g.st.SetQuotaStatus(context.WithoutCancel(ctx), tgt.QuotaID, domain.QuotaStatusOK, "")
			return
		}
		// refund reservation on every failure path
		if rerr := g.st.Release(context.WithoutCancel(ctx), tgt.QuotaID, tgt.Reserved); rerr != nil {
			log.Printf("[gateway] release failed: %v", rerr)
		}
		if ctx.Err() != nil {
			// client disconnected mid-request; not a channel failure — do not
			// mark the candidate unavailable and do not fail over.
			clientGone = true
			lastErrStr = "client disconnected"
			break
		}
		if upstream.IsCallerError(err) {
			// Caller's fault: don't take the channel out of rotation or fail over.
			callerErr = err
			lastErrStr = err.Error()
			break
		}
		// failover: mark unavailable and try the next candidate
		_ = g.st.SetQuotaStatus(context.WithoutCancel(ctx), tgt.QuotaID, domain.QuotaStatusUnavailable, err.Error())
		lastErrStr = err.Error()
		excluded[tgt.Channel.ID.Hex()+"|"+tgt.ActualModel] = true
	}
	if callerErr != nil {
		g.logs.submit(&domain.RequestLog{
			UserID: tok.UserID, UserName: userName, TokenID: tok.ID, TokenName: tok.Name, Endpoint: "/v1/images/generations",
			VirtualModel: meta.Model, Status: "error", Error: lastErrStr,
			LatencyMs: time.Since(start).Milliseconds(), CreatedAt: time.Now().UTC(),
		})
		log.Printf("[images] CALLER %s model=%s err=%s", tok.Name, meta.Model, lastErrStr)
		writeCallerUpstreamError(w, callerErr)
		return
	}
	if clientGone {
		g.logs.submit(&domain.RequestLog{
			UserID: tok.UserID, UserName: userName, TokenID: tok.ID, TokenName: tok.Name, Endpoint: "/v1/images/generations",
			VirtualModel: meta.Model, Status: "error", Error: "client disconnected",
			LatencyMs: time.Since(start).Milliseconds(), CreatedAt: time.Now().UTC(),
		})
		log.Printf("[images] client disconnected %s model=%s", tok.Name, meta.Model)
		return
	}
	if lastErrStr == "" {
		lastErrStr = "all channels unavailable"
	}
	finalErr := fmt.Sprintf("no available channel could serve this request: %s", lastErrStr)
	g.logs.submit(&domain.RequestLog{
		UserID: tok.UserID, UserName: userName, TokenID: tok.ID, TokenName: tok.Name, Endpoint: "/v1/images/generations",
		VirtualModel: meta.Model, Status: "error", Error: finalErr,
		LatencyMs: time.Since(start).Milliseconds(), CreatedAt: time.Now().UTC(),
	})
	openAIError(w, http.StatusServiceUnavailable, "api_error", "no_channel_available", finalErr)
}

func (g *Gateway) tryImages(ctx context.Context, w http.ResponseWriter, tok *domain.Token, userName string, body []byte, meta imagesMeta, tgt *route.Target) error {
	start := time.Now()
	reqBody, err := upstream.RewriteModel(body, tgt.ActualModel)
	if err != nil {
		return upstream.NewCallerError("bad request body: %v", err)
	}
	resp, err := g.up.Do(ctx, tgt.Channel, tgt.Key.Key, "/images/generations", reqBody)
	if err != nil {
		return fmt.Errorf("channel %s: %v", tgt.Channel.Name, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		eb, _ := io.ReadAll(io.LimitReader(resp.Body, maxUpstreamErrLen))
		return &upstream.HTTPError{
			Channel:    tgt.Channel.Name,
			StatusCode: resp.StatusCode,
			Status:     resp.Status,
			Body:       strings.TrimSpace(string(eb)),
		}
	}
	out, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("channel %s: read response: %v", tgt.Channel.Name, err)
	}
	images := upstream.CountImages(out)

	// settle: calls-mode charges chargePerCall per actually returned image
	var actual float64
	switch tgt.Mode {
	case domain.ModeCalls:
		cpc := tgt.ChargePerCall
		if cpc <= 0 {
			cpc = 1
		}
		actual = cpc * float64(images)
	default:
		actual = 0 // token mode not meaningful for images; reservation fully refunded
	}
	// WithoutCancel: settle even if the client disconnected, so the
	// reservation never leaks.
	g.settle(context.WithoutCancel(ctx), tgt, actual, tok, userName, "/v1/images/generations", meta.Model, tgt.ActualModel, "", 0, 0, 0, images, 0, 0, "success", "", time.Since(start).Milliseconds())

	copyHeaders(w.Header(), resp.Header)
	w.Header().Set("Content-Length", strconv.Itoa(len(out)))
	w.WriteHeader(resp.StatusCode)
	w.Write(out)
	return nil
}

// ---------- contents generations (audio generation) ----------

func isAudioTarget(tgt *route.Target) bool {
	switch strings.ToLower(strings.TrimSpace(tgt.Type)) {
	case domain.ModelTypeSpeech, "audio":
		return true
	}
	return false
}

// buildAudioRequest converts an OpenAI chat-completions request into an Ark
// audio contents/generations request when the resolved model type is audio.
func buildAudioRequest(chatBody []byte) ([]byte, *contentsMeta, error) {
	var src map[string]any
	if err := json.Unmarshal(chatBody, &src); err != nil {
		return nil, nil, fmt.Errorf("invalid JSON body: %v", err)
	}
	model, _ := src["model"].(string)
	if model == "" {
		return nil, nil, fmt.Errorf("model is required")
	}
	text, err := extractPromptText(src)
	if err != nil {
		return nil, nil, err
	}
	content := []any{map[string]any{"type": "text", "text": text}}
	out := map[string]any{
		"model":   model,
		"content": content,
	}
	for _, k := range []string{"output_format", "audio_config", "watermark"} {
		if v, ok := src[k]; ok && v != nil {
			out[k] = v
		}
	}
	if _, ok := out["output_format"]; !ok {
		out["output_format"] = "wav"
	}
	if _, ok := out["watermark"]; !ok {
		out["watermark"] = false
	}
	body, err := json.Marshal(out)
	if err != nil {
		return nil, nil, err
	}
	contentRaw, err := json.Marshal(content)
	if err != nil {
		return nil, nil, err
	}
	return body, &contentsMeta{Model: model, Content: contentRaw}, nil
}

// extractPromptText pulls the prompt text from chat messages (or a direct
// content field) to feed an audio generation request.
func extractPromptText(src map[string]any) (string, error) {
	if raw, ok := src["content"]; ok {
		if s := textFromContent(raw); s != "" {
			return s, nil
		}
	}
	msgs, _ := src["messages"].([]any)
	var fallback string
	for _, m := range msgs {
		msg, _ := m.(map[string]any)
		if msg == nil {
			continue
		}
		s := textFromContent(msg["content"])
		if s == "" {
			continue
		}
		role, _ := msg["role"].(string)
		if role == "user" || role == "" {
			return s, nil
		}
		if fallback == "" {
			fallback = s
		}
	}
	if fallback != "" {
		return fallback, nil
	}
	return "", fmt.Errorf(`messages text content is required`)
}

func textFromContent(v any) string {
	switch c := v.(type) {
	case string:
		return strings.TrimSpace(c)
	case []any:
		var parts []string
		for _, item := range c {
			part, _ := item.(map[string]any)
			if part == nil {
				continue
			}
			t, _ := part["type"].(string)
			if t != "" && t != "text" && t != "input_text" {
				continue
			}
			if s, ok := part["text"].(string); ok && strings.TrimSpace(s) != "" {
				parts = append(parts, s)
			}
		}
		return strings.TrimSpace(strings.Join(parts, "\n"))
	}
	return ""
}

func (g *Gateway) handleContentsGenerations(w http.ResponseWriter, r *http.Request) {
	tok, userName, ok := g.authenticate(w, r)
	if !ok {
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBody))
	if err != nil {
		openAIError(w, http.StatusBadRequest, "invalid_request_error", "", "failed to read request body")
		return
	}
	var meta contentsMeta
	if err := json.Unmarshal(body, &meta); err != nil {
		openAIError(w, http.StatusBadRequest, "invalid_request_error", "", "invalid JSON body: "+err.Error())
		return
	}
	if meta.Model == "" {
		openAIError(w, http.StatusBadRequest, "invalid_request_error", "", "model is required")
		return
	}
	if c := strings.TrimSpace(string(meta.Content)); len(c) < 2 || c[0] != '[' {
		openAIError(w, http.StatusBadRequest, "invalid_request_error", "content_required",
			`content array is required; audio generation uses content:[{"type":"text","text":"..."}], not messages`)
		return
	}

	ctx := r.Context()
	excluded := map[string]bool{}
	attempts := 0
	var lastErrStr string
	var callerErr error
	clientGone := false
	start := time.Now()

	for attempts < maxAttempts {
		attempts++
		tgt, _, err := g.engine.Pick(ctx, meta.Model, 0, 1, int64(g.cfg.DefaultReserveTokens()), excluded)
		if err != nil {
			if lastErrStr == "" {
				lastErrStr = err.Error()
			}
			break
		}
		err = withTransientRetry(ctx, func() error {
			return g.tryContents(ctx, w, tok, userName, body, meta, tgt)
		})
		if err == nil {
			_ = g.st.SetQuotaStatus(context.WithoutCancel(ctx), tgt.QuotaID, domain.QuotaStatusOK, "")
			return
		}
		if rerr := g.st.Release(context.WithoutCancel(ctx), tgt.QuotaID, tgt.Reserved); rerr != nil {
			log.Printf("[gateway] release failed: %v", rerr)
		}
		if ctx.Err() != nil {
			clientGone = true
			lastErrStr = "client disconnected"
			break
		}
		if upstream.IsCallerError(err) {
			callerErr = err
			lastErrStr = err.Error()
			break
		}
		_ = g.st.SetQuotaStatus(context.WithoutCancel(ctx), tgt.QuotaID, domain.QuotaStatusUnavailable, err.Error())
		lastErrStr = err.Error()
		excluded[tgt.Channel.ID.Hex()+"|"+tgt.ActualModel] = true
	}
	if callerErr != nil {
		g.logs.submit(&domain.RequestLog{
			UserID: tok.UserID, UserName: userName, TokenID: tok.ID, TokenName: tok.Name, Endpoint: "/v1/contents/generations",
			VirtualModel: meta.Model, Status: "error", Error: lastErrStr,
			LatencyMs: time.Since(start).Milliseconds(), CreatedAt: time.Now().UTC(),
		})
		log.Printf("[contents] CALLER %s model=%s err=%s", tok.Name, meta.Model, lastErrStr)
		writeCallerUpstreamError(w, callerErr)
		return
	}
	if clientGone {
		g.logs.submit(&domain.RequestLog{
			UserID: tok.UserID, UserName: userName, TokenID: tok.ID, TokenName: tok.Name, Endpoint: "/v1/contents/generations",
			VirtualModel: meta.Model, Status: "error", Error: "client disconnected",
			LatencyMs: time.Since(start).Milliseconds(), CreatedAt: time.Now().UTC(),
		})
		log.Printf("[contents] client disconnected %s model=%s", tok.Name, meta.Model)
		return
	}
	if lastErrStr == "" {
		lastErrStr = "all channels unavailable"
	}
	finalErr := fmt.Sprintf("no available channel could serve this request: %s", lastErrStr)
	g.logs.submit(&domain.RequestLog{
		UserID: tok.UserID, UserName: userName, TokenID: tok.ID, TokenName: tok.Name, Endpoint: "/v1/contents/generations",
		VirtualModel: meta.Model, Status: "error", Error: finalErr,
		LatencyMs: time.Since(start).Milliseconds(), CreatedAt: time.Now().UTC(),
	})
	log.Printf("[contents] FAIL %s model=%s err=%s", tok.Name, meta.Model, finalErr)
	openAIError(w, http.StatusServiceUnavailable, "api_error", "no_channel_available", finalErr)
}

func (g *Gateway) tryContents(ctx context.Context, w http.ResponseWriter, tok *domain.Token, userName string, body []byte, meta contentsMeta, tgt *route.Target) error {
	start := time.Now()
	reqBody, err := upstream.RewriteModel(body, tgt.ActualModel)
	if err != nil {
		return upstream.NewCallerError("bad request body: %v", err)
	}
	resp, err := g.up.Do(ctx, tgt.Channel, tgt.Key.Key, "/contents/generations", reqBody)
	if err != nil {
		return fmt.Errorf("channel %s: %v", tgt.Channel.Name, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		eb, _ := io.ReadAll(io.LimitReader(resp.Body, maxUpstreamErrLen))
		return &upstream.HTTPError{
			Channel:    tgt.Channel.Name,
			StatusCode: resp.StatusCode,
			Status:     resp.Status,
			Body:       strings.TrimSpace(string(eb)),
		}
	}
	out, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("channel %s: read response: %v", tgt.Channel.Name, err)
	}
	au := upstream.ParseAudioUsage(out)
	audios := au.Audios
	if audios < 1 {
		audios = 1
	}
	actual, tokens := audioCharge(tgt.Mode, tgt.ChargePerCall, tgt.Multiplier, tgt.Reserved, au)
	audioMs := au.BillableDurationMs()
	// WithoutCancel: settle even if the client disconnected, so the
	// reservation never leaks.
	g.settle(context.WithoutCancel(ctx), tgt, actual, tok, userName, "/v1/contents/generations", meta.Model, tgt.ActualModel, "", 0, tokens, tokens, 0, audios, audioMs, "success", "", time.Since(start).Milliseconds())

	copyHeaders(w.Header(), resp.Header)
	w.Header().Set("Content-Length", strconv.Itoa(len(out)))
	w.WriteHeader(resp.StatusCode)
	w.Write(out)
	return nil
}

// audioCharge computes quota consumption for an audio generation response.
// calls mode charges chargePerCall per generated audio (at least one on
// success). Token mode bills generated audio duration in minutes (1 minute = 1
// unit, fractional minutes allowed) times the quota multiplier, falling back
// to the reservation when the upstream omits duration.
func audioCharge(mode string, chargePerCall, multiplier, reserved float64, au upstream.AudioUsage) (actual float64, tokens int64) {
	audios := au.Audios
	if audios < 1 {
		audios = 1
	}
	if mode == domain.ModeCalls {
		cpc := chargePerCall
		if cpc <= 0 {
			cpc = 1
		}
		return cpc * float64(audios), 0
	}
	dur := au.BillableDurationMs()
	if dur <= 0 {
		return reserved, 0
	}
	mult := multiplier
	if mult <= 0 {
		mult = 1
	}
	minutes := float64(dur) / 60000
	return minutes * mult, int64(math.Round(minutes))
}

// ---------- helpers ----------

// writeCallerUpstreamError forwards an upstream error caused by the caller's
// request (bad params, unsupported modality, ...) back to the caller with its
// original status code, without marking the channel unavailable.
func writeCallerUpstreamError(w http.ResponseWriter, err error) {
	status := http.StatusBadRequest
	msg := err.Error()
	if he, ok := upstream.AsHTTPError(err); ok {
		status = he.StatusCode
		if he.Body != "" {
			msg = he.Body
		}
	}
	openAIError(w, status, "invalid_request_error", "upstream_invalid_request", msg)
}

// extractThinkingMode reports the explicit thinking toggle in the request body:
// "off" when disabled, "on" when enabled, "" when not set.
func extractThinkingMode(bmap map[string]any) string {
	switch t := bmap["thinking"].(type) {
	case bool:
		if t {
			return "on"
		}
		return "off"
	case string:
		switch t {
		case "off", "disabled", "false", "0":
			return "off"
		case "on", "enabled", "true", "1":
			return "on"
		}
	case map[string]any:
		if typ, _ := t["type"].(string); typ != "" {
			if typ == "disabled" || typ == "off" {
				return "off"
			}
			return "on"
		}
	}
	if v, ok := bmap["enable_thinking"].(bool); ok {
		if v {
			return "on"
		}
		return "off"
	}
	// vLLM / SiliconFlow / many Chinese providers nest the toggle here
	// (e.g. Qwen3 via chat_template_kwargs).
	if ck, ok := bmap["chat_template_kwargs"].(map[string]any); ok {
		if v, ok := ck["enable_thinking"].(bool); ok {
			if v {
				return "on"
			}
			return "off"
		}
	}
	// OpenAI o-series style: reasoning_effort present means reasoning is active.
	if s, ok := bmap["reasoning_effort"].(string); ok && s != "" {
		if s == "none" || s == "off" {
			return "off"
		}
		return "on"
	}
	return ""
}

func extractMaxTokens(bmap map[string]any) int64 {
	for _, k := range []string{"max_tokens", "max_completion_tokens"} {
		if v, ok := bmap[k]; ok {
			switch n := v.(type) {
			case float64:
				return int64(n)
			case json.Number:
				if i, err := n.Int64(); err == nil {
					return i
				}
			}
		}
	}
	return 0
}
