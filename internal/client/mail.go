package client

// MailView holds the account's one mail service; it is nil without one.
type MailView struct {
	Service *MailService `json:"service"`
}

type MailMutation struct {
	Resource *MailService `json:"resource"`
}

type MailService struct {
	ID              string          `json:"id"`
	Hostname        string          `json:"hostname"`
	Status          string          `json:"status"`
	StatusReason    string          `json:"statusReason"`
	Profile         string          `json:"profile"`
	StorageBytes    Version         `json:"storageBytes"`
	Nodes           []MailNode      `json:"nodes"`
	WebmailURL      string          `json:"webmailUrl"`
	SendAPIURL      string          `json:"sendApiUrl"`
	HostnameRecords []MailDNSRecord `json:"hostnameRecords"`
	Operations      []MailOperation `json:"operations"`
}

type MailOperation struct {
	State        string `json:"state"`
	ErrorMessage string `json:"errorMessage"`
}

type MailNode struct {
	DeviceID int64  `json:"deviceId"`
	VMMID    string `json:"vmmId"`
}

type MailDNSRecord struct {
	Purpose  string `json:"purpose"`
	Type     string `json:"type"`
	Name     string `json:"name"`
	Value    string `json:"value"`
	Priority int64  `json:"priority"`
}

type MailRelay struct {
	Host     string `json:"host"`
	Port     int64  `json:"port"`
	Security string `json:"security"`
	Username string `json:"username"`
}

// MailSettings is read and written as a whole.
type MailSettings struct {
	SpamLevel         string     `json:"spamLevel"`
	SpamAction        string     `json:"spamAction"`
	AllowedSenders    []string   `json:"allowedSenders"`
	BlockedSenders    []string   `json:"blockedSenders"`
	DefaultQuotaBytes Version    `json:"defaultQuotaBytes"`
	DefaultDailyLimit int64      `json:"defaultDailyLimit"`
	MaxMessageBytes   Version    `json:"maxMessageBytes"`
	PasswordMinLength int64      `json:"passwordMinLength"`
	TrashDays         int64      `json:"trashDays"`
	LogDays           int64      `json:"logDays"`
	KeepDeletedDays   int64      `json:"keepDeletedDays"`
	Webmail           bool       `json:"webmail"`
	Relay             *MailRelay `json:"relay,omitempty"`
	Revision          Version    `json:"revision"`
}

type MailDomain struct {
	ID                string          `json:"id"`
	Name              string          `json:"name"`
	Use               string          `json:"use"`
	AliasOf           string          `json:"aliasOf"`
	DNSMode           string          `json:"dnsMode"`
	Status            string          `json:"status"`
	StatusReason      string          `json:"statusReason"`
	Records           []MailDNSRecord `json:"records"`
	UnknownRecipients string          `json:"unknownRecipients"`
	CatchAllAddress   string          `json:"catchAllAddress"`
	PlusAddressing    bool            `json:"plusAddressing"`
}

type MailForwarding struct {
	To       []string `json:"to"`
	KeepCopy bool     `json:"keepCopy"`
}

type MailInbox struct {
	ID         string          `json:"id"`
	Address    string          `json:"address"`
	Name       string          `json:"name"`
	Status     string          `json:"status"`
	Aliases    []string        `json:"aliases"`
	QuotaBytes Version         `json:"quotaBytes"`
	DailyLimit int64           `json:"dailyLimit"`
	CanSend    bool            `json:"canSend"`
	Forwarding *MailForwarding `json:"forwarding"`
}

type MailInboxSecret struct {
	Inbox MailInbox `json:"inbox"`
}

type MailAddress struct {
	ID           string   `json:"id"`
	Address      string   `json:"address"`
	Kind         string   `json:"kind"`
	Name         string   `json:"name"`
	DeliversTo   []string `json:"deliversTo"`
	CanSendAs    bool     `json:"canSendAs"`
	InternalOnly bool     `json:"internalOnly"`
}

type MailApp struct {
	ID             string   `json:"id"`
	Name           string   `json:"name"`
	Username       string   `json:"username"`
	Status         string   `json:"status"`
	AllowedSenders []string `json:"allowedSenders"`
	DailyLimit     int64    `json:"dailyLimit"`
}

// MailAppSecret has the one secret of an app in two forms; both are shown once.
type MailAppSecret struct {
	App      MailApp `json:"app"`
	Password string  `json:"password"`
	APIKey   string  `json:"apiKey"`
}

type MailWebhook struct {
	ID     string   `json:"id"`
	URL    string   `json:"url"`
	Events []string `json:"events"`
	Status string   `json:"status"`
}

type MailWebhookSecret struct {
	Webhook MailWebhook `json:"webhook"`
	Secret  string      `json:"secret"`
}

type MailList[T any] struct {
	Items []T `json:"items"`
}
