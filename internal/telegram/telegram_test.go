package telegram

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/matthew-jones-uk/duller/internal/updater"
)

var now = time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)

func TestMessage(t *testing.T) {
	rep := updater.Report{Results: []updater.Result{
		{Container: "ok", Image: "nginx:1", State: updater.UpToDate},
		{Container: "wait", Image: "nginx:2", State: updater.Deferred},
		{Container: "skip", Image: "pg:16", State: updater.Skipped},
		{
			Container: "myapp", Image: "ghcr.io/example/app:stable", State: updater.Updated,
			Target: "ghcr.io/example/app:stable", FromVersion: "2026.11.3", ToVersion: "2026.12.0", Built: now.Add(-100 * time.Hour),
		},
		{
			Container: "db", Image: "postgres:16.2", State: updater.Updated,
			Target: "postgres:16.3", FromVersion: "16.2", ToVersion: "16.3", Built: now.Add(-3 * time.Hour),
		},
		{Container: "web", Image: "app:1", State: updater.RolledBack, Target: "app:1.1", Err: errors.New("new container is unhealthy")},
		{Container: "api", Image: "api:2", State: updater.Failed, Err: errors.New("check failed: 401")},
		{Container: "dry", Image: "x:1", State: updater.UpdateAvailable, Target: "x:1.1", ToVersion: "1.1"},
	}}

	got := Message(rep, false, now)
	for _, want := range []string{
		"✅ myapp updated: ghcr.io/example/app:stable 2026.11.3 → 2026.12.0, built 4d ago",
		"✅ db updated: postgres:16.3 (was postgres:16.2) 16.2 → 16.3, built 3h ago",
		"↩️ web update to app:1.1 failed, old container restored: new container is unhealthy",
		"❌ api (api:2): check failed: 401",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("message missing %q:\n%s", want, got)
		}
	}
	for _, unwanted := range []string{"ok", "wait", "skip", "dry"} {
		if strings.Contains(got, unwanted+" ") {
			t.Errorf("message should not mention %q:\n%s", unwanted, got)
		}
	}

	if got := Message(rep, true, now); !strings.Contains(got, "🔎 dry would update: x:1.1 (was x:1) → 1.1") {
		t.Errorf("dry-run message missing would-update line:\n%s", got)
	}
	if got := Message(updater.Report{Results: rep.Results[:3]}, false, now); got != "" {
		t.Errorf("nothing to report, got %q", got)
	}
	if got := Message(updater.Report{Err: errors.New("list containers: boom")}, false, now); !strings.Contains(got, "🚨 duller run failed: list containers: boom") {
		t.Errorf("run failure message = %q", got)
	}
}

func TestSend(t *testing.T) {
	var gotPath, gotChat, gotText string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		_ = r.ParseForm()
		gotChat, gotText = r.PostForm.Get("chat_id"), r.PostForm.Get("text")
		if gotChat == "bad" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"ok":false,"description":"Bad Request: chat not found"}`))
			return
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	c := &Client{Token: "123:abc", ChatID: "42", BaseURL: srv.URL}
	if err := c.Send(context.Background(), "hello"); err != nil {
		t.Fatal(err)
	}
	if gotPath != "/bot123:abc/sendMessage" || gotChat != "42" || gotText != "hello" {
		t.Errorf("request = %s chat=%s text=%s", gotPath, gotChat, gotText)
	}

	c.ChatID = "bad"
	if err := c.Send(context.Background(), "hello"); err == nil || !strings.Contains(err.Error(), "chat not found") {
		t.Errorf("err = %v, want telegram's description", err)
	}

	c = &Client{Token: "123:secret", ChatID: "42", BaseURL: "http://127.0.0.1:1"}
	if err := c.Send(context.Background(), "hello"); err == nil || strings.Contains(err.Error(), "secret") {
		t.Errorf("err = %v, want an error without the token", err)
	}
}
