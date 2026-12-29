package upstream

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// HTTPError preserves an upstream error response so the gateway can classify it
// before deciding whether to mark the channel unhealthy or fail over.
type HTTPError struct {
	Channel    string
	StatusCode int
	Status     string
	Body       string
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("channel %s: upstream %s: %s", e.Channel, e.Status, e.Body)
}

// CallerError marks a failure caused by the client request (bad params,
// unsupported modality, ...) rather than by the channel.
type CallerError struct {
	Msg string
}

func (e *CallerError) Error() string {
	return e.Msg
}

// NewCallerError builds a CallerError with a formatted message.
func NewCallerError(format string, args ...any) error {
	return &CallerError{Msg: fmt.Sprintf(format, args...)}
}

// AsHTTPError extracts an HTTPError from err, if present.
func AsHTTPError(err error) (*HTTPError, bool) {
	var he *HTTPError
	if errors.As(err, &he) {
		return he, true
	}
	return nil, false
}

// IsCallerError reports whether an upstream failure should be returned to the
// caller instead of marking the channel unavailable and failing over.
//
// Only failures that indicate the request itself is invalid are caller errors:
// bad parameters, unsupported modality, payload too large, etc. Channel faults
// (insufficient balance/quota, auth failures, rate limits, connection problems,
// 5xx) must still take the channel out of rotation.
func IsCallerError(err error) bool {
	var ce *CallerError
	if errors.As(err, &ce) {
		return true
	}
	he, ok := AsHTTPError(err)
	if !ok {
		return false
	}
	// Some providers report exhausted balance or an invalid key with HTTP 400
	// instead of 402/403/429. Treat those body markers as channel faults.
	if hasChannelFaultMarker(he.Body) {
		return false
	}
	switch he.StatusCode {
	case http.StatusBadRequest, // 400 invalid parameters / unsupported modality
		http.StatusRequestEntityTooLarge, // 413
		http.StatusUnsupportedMediaType,  // 415
		http.StatusUnprocessableEntity:   // 422
		return true
	}
	return false
}

// IsTransientError reports whether an upstream failure is a temporary
// cold-start/loading condition that is worth retrying on the same channel
// (e.g. Ark's 500 "ModelLoading" while a model instance is being loaded)
// instead of marking the channel unavailable and failing over.
func IsTransientError(err error) bool {
	he, ok := AsHTTPError(err)
	if !ok {
		return false
	}
	if he.StatusCode != http.StatusInternalServerError &&
		he.StatusCode != http.StatusServiceUnavailable &&
		he.StatusCode != http.StatusBadGateway {
		return false
	}
	s := strings.ToLower(he.Body)
	markers := []string{
		"modelloading",
		"model is currently being loaded",
		"currently being loaded",
		"模型正在加载",
		"模型加载中",
	}
	for _, m := range markers {
		if strings.Contains(s, m) {
			return true
		}
	}
	return false
}

// hasChannelFaultMarker looks for phrases that indicate the channel itself is
// the problem, used to override status-code based classification.
func hasChannelFaultMarker(body string) bool {
	s := strings.ToLower(body)
	markers := []string{
		// quota / billing
		"insufficient quota", "insufficient_quota", "insufficient balance",
		"insufficient_balance", "insufficient credit", "insufficient funds",
		"quota exceeded", "quota_exceeded", "exceeded your current quota",
		"billing", "payment required", "out of credit", "no credit",
		"余额不足", "额度不足", "配额不足", "欠费", "已用尽", "请充值",
		// auth / key
		"invalid api key", "invalid_api_key", "invalid api_key", "incorrect api key",
		"authentication", "unauthorized", "permission denied", "invalid key",
		"密钥无效", "认证失败", "无权访问",
	}
	for _, m := range markers {
		if strings.Contains(s, m) {
			return true
		}
	}
	return false
}
