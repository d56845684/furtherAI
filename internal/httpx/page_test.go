package httpx

import (
	"net/http/httptest"
	"testing"
)

func TestPageParams(t *testing.T) {
	for q, want := range map[string][3]int{"": {100, 0, 1}, "?limit=2&cursor=4": {2, 4, 1}, "?limit=0": {0, 0, 0}, "?limit=501": {0, 0, 0}, "?cursor=x": {0, 0, 0}, "?cursor=-1": {0, 0, 0}} {
		l, o, ok := PageParams(httptest.NewRequest("GET", "/"+q, nil))
		if got := [3]int{l, o, map[bool]int{true: 1}[ok]}; ok != (want[2] == 1) || (ok && got != want) {
			t.Errorf("%q: %v, want %v", q, got, want)
		}
	}
	if NextOffset(1, 2, 4) != nil || *NextOffset(2, 2, 4) != "6" {
		t.Error("NextOffset")
	}
}

func TestChangeReason(t *testing.T) {
	for sent, want := range map[string]string{"%E4%B8%8D%E7%94%A8%E4%BA%86": "不用了", "OPS-1 cleanup": "OPS-1 cleanup", "100% sure": "100% sure", "": ""} {
		r := httptest.NewRequest("DELETE", "/", nil)
		r.Header.Set("X-Change-Reason", sent)
		if got := ChangeReason(r); got != want {
			t.Errorf("%q → %q, want %q", sent, got, want)
		}
	}
}
