package nextgin

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
)

// SSRContextHeader carries Go-verified per-request context (such as the
// authenticated user/session) to Next.js Server Components.
//
// Pool always strips any client-supplied SSRContextHeader before forwarding
// to workers (fail-closed) and only sets it from WithSSRContext.
const SSRContextHeader = "X-Nextgin-Context"

type ssrContextKey struct{}

// WithSSRContext attaches a JSON-serializable value to r's context so the
// worker pool encodes it into SSRContextHeader when forwarding to Next.js.
func WithSSRContext(r *http.Request, data any) *http.Request {
	ctx := context.WithValue(r.Context(), ssrContextKey{}, data)
	return r.WithContext(ctx)
}

func ssrContextFromRequest(r *http.Request) (any, bool) {
	v := r.Context().Value(ssrContextKey{})
	return v, v != nil
}

func encodeSSRContextHeader(v any) (string, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}
