package scm

import (
	"strings"
	"testing"
)

func TestRenderCommentLinksReports(t *testing.T) {
	body := RenderComment(Report{
		PreviewID: "p", State: StateReady, URL: "https://a.example/",
		Links: []Link{{Title: "Visual [diff] | x", URL: "https://dash.example/reports/p/v/"}},
	})
	want := `[Preview](https://a.example/) · [Visual \[diff\] \| x](https://dash.example/reports/p/v/)`
	if !strings.Contains(body, want) {
		t.Fatalf("comment does not contain %q:\n%s", want, body)
	}
}
