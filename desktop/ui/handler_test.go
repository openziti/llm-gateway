package ui

import (
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
)

func TestHandler(t *testing.T) {
	page := newHandler(fstest.MapFS{
		"index.html":    {Data: []byte("the page")},
		"assets/app.js": {Data: []byte("code()")},
	})
	for _, tc := range []struct {
		target string
		code   int
		body   string
	}{
		{"/", 200, "the page"},
		{"/index.html", 200, "the page"},
		{"/lab", 200, "the page"},
		{"/assets/app.js", 200, "code()"},
		{"/assets/absent.js", 404, "not_found_error"},
	} {
		w := httptest.NewRecorder()
		page.ServeHTTP(w, httptest.NewRequest("GET", tc.target, nil))
		if w.Code != tc.code || !strings.Contains(w.Body.String(), tc.body) {
			t.Errorf("%s: answered %d %q", tc.target, w.Code, w.Body)
		}
	}

	w := httptest.NewRecorder()
	newHandler(fstest.MapFS{}).ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
	if w.Code != 404 || !strings.Contains(w.Body.String(), "this build has no page") {
		t.Errorf("with no page embedded: answered %d %q", w.Code, w.Body)
	}
}
