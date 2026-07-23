package provider

// Preset holds default connection parameters for a mailbox provider.
type Preset struct {
	ID                string
	Name              string
	IMAPHost          string
	IMAPPort          int
	IMAPTLSMode       string
	SMTPHost          string
	SMTPPort          int
	SMTPTLSMode       string
	AuthType          string
	AuthOptions       []string
	CredentialLabel   string
	CredentialHint    string
	RequiresIMAPHost  bool
	Available         bool
	UnavailableReason string
	InboxFolder       string
	SpamFolder        string
}

// All returns built-in presets.
func All() []Preset {
	return []Preset{
		{
			ID: "gmail", Name: "Gmail",
			IMAPHost: "imap.gmail.com", IMAPPort: 993, IMAPTLSMode: "ssl",
			SMTPHost: "smtp.gmail.com", SMTPPort: 465, SMTPTLSMode: "ssl",
			AuthType: "app_password", AuthOptions: []string{"app_password"},
			CredentialLabel: "应用专用密码",
			CredentialHint:  "Gmail 收信需要开启两步验证并生成应用专用密码，不能填写普通登录密码。",
			Available:       true, InboxFolder: "INBOX", SpamFolder: "[Gmail]/Spam",
		},
		{
			ID: "microsoft", Name: "Outlook / Microsoft 365",
			IMAPHost: "outlook.office365.com", IMAPPort: 993, IMAPTLSMode: "ssl",
			SMTPHost: "smtp.office365.com", SMTPPort: 587, SMTPTLSMode: "starttls",
			AuthType: "app_password", AuthOptions: []string{"app_password", "oauth2", "password"},
			CredentialLabel: "应用密码",
			CredentialHint:  "请在 Microsoft 账户安全设置中开启两步验证并生成应用密码，普通登录密码无法用于 IMAP。",
			Available:       true,
			InboxFolder:     "INBOX", SpamFolder: "Junk",
		},
		{
			ID: "hotmail", Name: "Hotmail / Live",
			IMAPHost: "outlook.office365.com", IMAPPort: 993, IMAPTLSMode: "ssl",
			SMTPHost: "smtp.office365.com", SMTPPort: 587, SMTPTLSMode: "starttls",
			AuthType: "app_password", AuthOptions: []string{"app_password", "oauth2", "password"},
			CredentialLabel: "应用密码",
			CredentialHint:  "Hotmail/Live 与 Outlook 共用同一服务器，请在 Microsoft 账户安全设置中生成应用密码。",
			Available:       true,
			InboxFolder:     "INBOX", SpamFolder: "Junk",
		},
		{
			ID: "qq", Name: "QQ 邮箱",
			IMAPHost: "imap.qq.com", IMAPPort: 993, IMAPTLSMode: "ssl",
			SMTPHost: "smtp.qq.com", SMTPPort: 465, SMTPTLSMode: "ssl",
			AuthType: "app_password", AuthOptions: []string{"app_password"},
			CredentialLabel: "客户端授权码",
			CredentialHint:  "请先在 QQ 邮箱设置中开启 IMAP 服务并生成客户端授权码。",
			Available:       true, InboxFolder: "INBOX", SpamFolder: "Junk",
		},
		{
			ID: "163", Name: "163 邮箱",
			IMAPHost: "imap.163.com", IMAPPort: 993, IMAPTLSMode: "ssl",
			SMTPHost: "smtp.163.com", SMTPPort: 465, SMTPTLSMode: "ssl",
			AuthType: "app_password", AuthOptions: []string{"app_password"},
			CredentialLabel: "客户端授权码",
			CredentialHint:  "请先在 163 邮箱设置中开启 IMAP 服务并生成客户端授权码。",
			Available:       true, InboxFolder: "INBOX", SpamFolder: "垃圾邮件",
		},
		{
			ID: "generic", Name: "通用 IMAP",
			IMAPHost: "", IMAPPort: 993, IMAPTLSMode: "ssl",
			SMTPHost: "", SMTPPort: 465, SMTPTLSMode: "ssl",
			AuthType: "password", AuthOptions: []string{"password", "app_password"},
			CredentialLabel:  "邮箱密码或授权码",
			CredentialHint:   "填写邮箱服务商提供的 IMAP 登录密码、应用密码或授权码。",
			RequiresIMAPHost: true, Available: true,
			InboxFolder: "INBOX", SpamFolder: "Junk",
		},
	}
}

// Get returns a preset by id.
func Get(id string) (Preset, bool) {
	for _, p := range All() {
		if p.ID == id {
			return p, true
		}
	}
	return Preset{}, false
}

// SupportsAuth reports whether the preset accepts an authentication method.
func (p Preset) SupportsAuth(authType string) bool {
	for _, option := range p.AuthOptions {
		if option == authType {
			return true
		}
	}
	return false
}

// Apply fills empty account connection fields from preset.
func Apply(p Preset, imapHost string, imapPort int, imapTLS, smtpHost string, smtpPort int, smtpTLS string) (string, int, string, string, int, string) {
	if imapHost == "" {
		imapHost = p.IMAPHost
	}
	if imapPort == 0 {
		imapPort = p.IMAPPort
	}
	if imapTLS == "" {
		imapTLS = p.IMAPTLSMode
	}
	if smtpHost == "" {
		smtpHost = p.SMTPHost
	}
	if smtpPort == 0 {
		smtpPort = p.SMTPPort
	}
	if smtpTLS == "" {
		smtpTLS = p.SMTPTLSMode
	}
	return imapHost, imapPort, imapTLS, smtpHost, smtpPort, smtpTLS
}
