package httpx

import (
	"net/http"
	"net/url"
	"strconv"
)

// PageParams reads ?limit= (1..500, default 100) and ?cursor= for lists that
// page by position. ok is false when either is malformed.
// ponytail: the cursor is an offset — fine for short per-user lists with a
// composite sort order; a row inserted between two requests can shift a page
// by one. Lists that grow without bound use keyset cursors instead (authz).
func PageParams(r *http.Request) (limit, offset int, ok bool) {
	limit = 100
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 500 {
			return 0, 0, false
		}
		limit = n
	}
	if v := r.URL.Query().Get("cursor"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return 0, 0, false
		}
		offset = n
	}
	return limit, offset, true
}

// NextOffset is the cursor after a page of n rows; nil when that was the last page.
func NextOffset(n, limit, offset int) *string {
	if n < limit {
		return nil
	}
	c := strconv.Itoa(offset + n)
	return &c
}

// ChangeReason is the X-Change-Reason header of a request that has no body to
// carry a reason (DELETE, a YAML upload). Header values are Latin-1 on the wire
// and browsers refuse anything else, so clients percent-encode it; a value that
// is not valid percent-encoding is taken as it is.
func ChangeReason(r *http.Request) string {
	v := r.Header.Get("X-Change-Reason")
	if d, err := url.PathUnescape(v); err == nil {
		return d
	}
	return v
}
