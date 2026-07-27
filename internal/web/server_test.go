package web

import (
	"testing"
)

func TestEmbeddedTemplatesParse(t *testing.T) {
	if server := New(Deps{}); server == nil || server.tpl == nil {
		t.Fatal("New returned a server without parsed templates")
	}
}

func TestFormatChinaTime(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{name: "UTC", input: "2026-07-27T02:36:33Z", want: "2026-07-27 10:36:33"},
		{name: "RFC3339 offset", input: "2026-07-27T10:36:33+08:00", want: "2026-07-27 10:36:33"},
		{name: "empty", input: "", want: "-"},
		{name: "invalid unchanged", input: "unknown", want: "unknown"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := formatChinaTime(tt.input); got != tt.want {
				t.Fatalf("formatChinaTime(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}
