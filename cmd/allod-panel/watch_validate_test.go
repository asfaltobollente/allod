package main

import (
	"strings"
	"testing"

	"github.com/asfaltobollente/allod/internal/state"
)

func TestValidateSentinelConfigValidCases(t *testing.T) {
	validConfigs := []*state.SentinelConfigRecord{
		{},
		{
			Mode:                 "push",
			VPSHost:              "100.64.0.12",
			VPSPort:              8443,
			SecretToken:          "tok_abc-123.XYZ",
			PushIntervalSeconds:  60,
			TelegramBotToken:     "123456:ABC-DEF1234_xyz",
			TelegramChatID:       "-1001234567890",
			WeatherCity:          "Roma",
			DigestTime:           "08:30",
			DownThresholdSeconds: 300,
			VPSSetupKey:          "setup-123",
		},
		{
			Mode:           "mesh",
			VPSHost:        "[fd7a:115c::1]:8080",
			WeatherCity:    "L'Aquila",
			TelegramChatID: "@allod_alerts",
		},
	}

	for i, cfg := range validConfigs {
		c := *cfg
		if err := validateSentinelConfig(&c); err != nil {
			t.Errorf("case %d: unexpected validation error: %v", i, err)
		}
	}
}

func TestValidateSentinelConfigRejectsInjectionAndOutOfRange(t *testing.T) {
	invalidConfigs := []struct {
		name string
		cfg  state.SentinelConfigRecord
	}{
		{"bad mode", state.SentinelConfigRecord{Mode: "push\nALLOD_EOF"}},
		{"bad host", state.SentinelConfigRecord{VPSHost: `evil.com"; id #`}},
		{"neg port", state.SentinelConfigRecord{VPSPort: -1}},
		{"huge port", state.SentinelConfigRecord{VPSPort: 70000}},
		{"neg push interval", state.SentinelConfigRecord{PushIntervalSeconds: -10}},
		{"huge threshold", state.SentinelConfigRecord{DownThresholdSeconds: 999999}},
		{"secret newline", state.SentinelConfigRecord{SecretToken: "abc\nrm -rf /"}},
		{"secret quote", state.SentinelConfigRecord{SecretToken: `abc"def`}},
		{"bot token shell", state.SentinelConfigRecord{TelegramBotToken: `123:abc" ]; id #`}},
		{"chat id shell", state.SentinelConfigRecord{TelegramChatID: `12345" || id`}},
		{"weather backtick", state.SentinelConfigRecord{WeatherCity: "Roma`id`"}},
		{"weather heredoc break", state.SentinelConfigRecord{WeatherCity: "Roma\nALLOD_EOF\nid"}},
		{"bad digest time", state.SentinelConfigRecord{DigestTime: "25:99"}},
		{"setup key shell", state.SentinelConfigRecord{VPSSetupKey: "$(whoami)"}},
	}

	for _, tc := range invalidConfigs {
		t.Run(tc.name, func(t *testing.T) {
			cfg := tc.cfg
			if err := validateSentinelConfig(&cfg); err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
		})
	}
}

func TestIsValidWatchHost(t *testing.T) {
	for _, good := range []string{"100.64.0.10:8080", "nas.local", "[fd7a::1]:8443", "192.168.1.50:8080"} {
		if !isValidWatchHost(good) {
			t.Errorf("expected valid host %q", good)
		}
	}
	for _, bad := range []string{"", "host with space", `evil.com";id`, "a\nb", "foo$(bar)"} {
		if isValidWatchHost(bad) {
			t.Errorf("expected invalid host %q", bad)
		}
	}
}

func TestBuildWatchTelegramTestBlock(t *testing.T) {
	if got := buildWatchTelegramTestBlock(false); got != "" {
		t.Fatalf("expected empty block when disabled, got %q", got)
	}
	got := buildWatchTelegramTestBlock(true)
	if !strings.Contains(got, "/usr/local/bin/allod-watch test-telegram") {
		t.Fatalf("expected test-telegram command in block, got %q", got)
	}
	if strings.Contains(got, "if [ -n") {
		t.Fatalf("telegram block must not interpolate secrets into shell conditionals: %q", got)
	}
}
