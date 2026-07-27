package imapclient

import (
	"errors"
	"strings"
	"testing"
)

func TestExplainOAuthAuthErrorAddsMailboxGuidance(t *testing.T) {
	original := errors.New("imap: NO User is authenticated but not connected.")
	explained := explainOAuthAuthError(original)
	if !errors.Is(explained, original) {
		t.Fatal("explained error no longer wraps the original error")
	}
	for _, want := range []string{"Outlook 邮箱", "开启 IMAP", "别名"} {
		if !strings.Contains(explained.Error(), want) {
			t.Fatalf("explained error %q does not contain %q", explained, want)
		}
	}
}

func TestExplainOAuthAuthErrorLeavesOtherErrorsUnchanged(t *testing.T) {
	original := errors.New("imap: NO invalid token")
	if got := explainOAuthAuthError(original); got != original {
		t.Fatalf("other OAuth error changed to %q", got)
	}
}

func TestExplainPasswordAuthErrorAddsGmailGuidance(t *testing.T) {
	original := errors.New("imap: NO [AUTHENTICATIONFAILED] Invalid credentials")
	explained := explainPasswordAuthError(original, AccountConn{Host: "imap.gmail.com"})
	if !errors.Is(explained, original) {
		t.Fatal("explained error no longer wraps the original error")
	}
	for _, want := range []string{"两步验证", "16 位应用专用密码", "普通登录密码"} {
		if !strings.Contains(explained.Error(), want) {
			t.Fatalf("explained error %q does not contain %q", explained, want)
		}
	}
}

func TestExplainPasswordAuthErrorLeavesOtherProvidersUnchanged(t *testing.T) {
	original := errors.New("imap: NO [AUTHENTICATIONFAILED] Invalid credentials")
	if got := explainPasswordAuthError(original, AccountConn{Host: "imap.example.com"}); got != original {
		t.Fatalf("non-Gmail error changed to %q", got)
	}
}
