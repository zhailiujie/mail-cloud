package web

import "testing"

func TestEmbeddedTemplatesParse(t *testing.T) {
	if server := New(Deps{}); server == nil || server.tpl == nil {
		t.Fatal("New returned a server without parsed templates")
	}
}
