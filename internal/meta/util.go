package meta

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"
)

func jsonErr(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

// retryAfter reads a Retry-After header in seconds, else def.
func retryAfter(resp *http.Response, def time.Duration) time.Duration {
	if n, err := strconv.Atoi(strings.TrimSpace(resp.Header.Get("Retry-After"))); err == nil && n > 0 && n < 86400 {
		return time.Duration(n) * time.Second
	}
	return def
}

// refusal is the answer passed on while a service refuses calls.
func refusal(wait time.Duration) cached {
	return cached{Status: http.StatusTooManyRequests, Type: "application/json",
		Body: []byte(`{"error":"rate limited, retry in ` + strconv.Itoa(int(wait.Seconds())+1) + ` s"}`)}
}
