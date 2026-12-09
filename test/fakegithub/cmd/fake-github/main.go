// Command fake-github serves a fake GitHub for end-to-end tests: the REST
// endpoints the app authenticates with, GraphQL, webhook deliveries to
// feedback-webhook, and the control API under /_fake/. See package
// fakegithub for what it models.
//
// Every flag can also be set with an environment variable: FAKE_GITHUB_
// and the flag's name in capitals with _ for -, such as
// FAKE_GITHUB_WEBHOOK_URL.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"go.miloapis.com/feedback/test/fakegithub"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "fake-github:", err)
		os.Exit(1)
	}
}

// env is the environment variable for a flag.
func env(name string) string {
	return "FAKE_GITHUB_" + strings.ToUpper(strings.ReplaceAll(name, "-", "_"))
}

func str(name, def, usage string) *string {
	if v, ok := os.LookupEnv(env(name)); ok {
		def = v
	}
	return flag.String(name, def, usage+" ($"+env(name)+")")
}

func num(name string, def int64, usage string) *int64 {
	if v, ok := os.LookupEnv(env(name)); ok {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			def = n
		}
	}
	return flag.Int64(name, def, usage+" ($"+env(name)+")")
}

func boolean(name string, usage string) *bool {
	def := false
	if v, ok := os.LookupEnv(env(name)); ok {
		def, _ = strconv.ParseBool(v)
	}
	return flag.Bool(name, def, usage+" ($"+env(name)+")")
}

func run() error {
	listen := str("listen", ":8080", "address to serve on")
	appID := num("app-id", 0, "GitHub App ID app JWTs must name; 0 accepts any")
	appSlug := str("app-slug", "datum-cloud-feedback", `app slug; issues it creates are by "<slug>[bot]"`)
	webhookURL := str("webhook-url", "", "where to deliver webhooks, such as http://feedback-webhook:8080/webhook; empty records them without sending")
	webhookSecret := str("webhook-secret", "", "webhook secret to sign deliveries with")
	webhookSecretFile := str("webhook-secret-file", "", "file holding the webhook secret, instead of --webhook-secret")
	webhooksDisabled := boolean("webhooks-disabled", "record webhooks without sending them, until enabled through the control API")
	seedFile := str("seed", "", "JSON or YAML seed file to load at start")
	htmlBase := str("html-base-url", "https://github.com", "start of html URLs")
	rateLimit := num("rate-limit", 5000, "each installation's hourly GraphQL rate limit")
	flag.Parse()

	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	secret := *webhookSecret
	if *webhookSecretFile != "" {
		b, err := os.ReadFile(*webhookSecretFile)
		if err != nil {
			return err
		}
		secret = strings.TrimSpace(string(b))
	}
	srv := fakegithub.New(fakegithub.Options{
		AppID: *appID, AppSlug: *appSlug, WebhookURL: *webhookURL, WebhookSecret: secret, WebhooksDisabled: *webhooksDisabled,
		HTMLBaseURL: *htmlBase, RateLimit: int(*rateLimit), Logger: log,
	})
	defer srv.Close()
	if *seedFile != "" {
		b, err := os.ReadFile(*seedFile)
		if err != nil {
			return err
		}
		seed, err := fakegithub.ParseSeed(b)
		if err != nil {
			return fmt.Errorf("%s: %w", *seedFile, err)
		}
		if err := srv.Apply(seed); err != nil {
			return fmt.Errorf("%s: %w", *seedFile, err)
		}
	}

	hs := &http.Server{Addr: *listen, Handler: srv, ReadHeaderTimeout: 10 * time.Second}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = hs.Shutdown(shutdown)
	}()
	log.Info("Serving a fake GitHub", "addr", *listen, "appID", *appID, "webhookURL", *webhookURL)
	if err := hs.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
