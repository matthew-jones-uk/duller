// Package telegram sends a summary of each run's updates and failures to a
// Telegram chat through the Bot API.
package telegram

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/matthew-jones-uk/duller/internal/updater"
)

// maxLen is Telegram's message length limit.
const maxLen = 4096

// Client sends messages to one chat.
type Client struct {
	Token  string
	ChatID string
	// BaseURL defaults to https://api.telegram.org; set in tests.
	BaseURL string
	HTTP    *http.Client
}

// Send posts text to the chat.
func (c *Client) Send(ctx context.Context, text string) error {
	base := c.BaseURL
	if base == "" {
		base = "https://api.telegram.org"
	}
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	if len(text) > maxLen {
		text = strings.ToValidUTF8(text[:maxLen-3], "") + "…"
	}
	form := url.Values{"chat_id": {c.ChatID}, "text": {text}, "disable_web_page_preview": {"true"}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/bot"+c.Token+"/sendMessage", strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := hc.Do(req)
	if err != nil {
		// The URL contains the token; don't let it reach the logs.
		return fmt.Errorf("send message: %s", strings.ReplaceAll(err.Error(), c.Token, "<token>"))
	}
	defer resp.Body.Close()
	var body struct {
		OK          bool   `json:"ok"`
		Description string `json:"description"`
	}
	_ = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&body)
	if resp.StatusCode != http.StatusOK || !body.OK {
		return fmt.Errorf("send message: telegram returned %s: %s", resp.Status, body.Description)
	}
	return nil
}

// Message builds the message for a run: updates, rollbacks and failures, plus
// would-be updates when dryRun is set. It returns "" when there is nothing
// to report.
func Message(rep updater.Report, dryRun bool, now time.Time) string {
	var lines []string
	if rep.Err != nil {
		lines = append(lines, "🚨 duller run failed: "+rep.Err.Error())
	}
	for _, r := range rep.Results {
		switch r.State {
		case updater.Updated:
			lines = append(lines, "✅ "+r.Container+" updated: "+change(r, now))
		case updater.UpdateAvailable:
			if dryRun {
				lines = append(lines, "🔎 "+r.Container+" would update: "+change(r, now))
			}
		case updater.RolledBack:
			lines = append(lines, fmt.Sprintf("↩️ %s update to %s failed, old container restored: %v", r.Container, r.Target, r.Err))
		case updater.Failed:
			lines = append(lines, fmt.Sprintf("❌ %s (%s): %v", r.Container, r.Image, r.Err))
		}
	}
	return strings.Join(lines, "\n\n")
}

// StartupFailure is the message for an error that stops duller before a run.
func StartupFailure(err error) string {
	return "🚨 duller could not start: " + err.Error()
}

// change describes an update, e.g.
// "ghcr.io/example/app:stable 2026.11.3 → 2026.12.0 (built 4d ago)".
func change(r updater.Result, now time.Time) string {
	var b strings.Builder
	b.WriteString(r.Target)
	if r.Target != r.Image {
		b.WriteString(" (was " + r.Image + ")")
	}
	switch {
	case r.FromVersion != "" && r.ToVersion != "":
		b.WriteString(" " + r.FromVersion + " → " + r.ToVersion)
	case r.ToVersion != "":
		b.WriteString(" → " + r.ToVersion)
	default:
		b.WriteString(" (new build)")
	}
	if !r.Built.IsZero() {
		b.WriteString(", built " + ago(now.Sub(r.Built)) + " ago")
	}
	return b.String()
}

func ago(d time.Duration) string {
	switch {
	case d >= 48*time.Hour:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	case d >= time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	default:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	}
}
