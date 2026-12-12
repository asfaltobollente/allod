package main

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/asfaltobollente/allod/internal/state"
)

var (
	validWatchHostRegex        = regexp.MustCompile(`^[A-Za-z0-9.\-\[\]:]{1,255}$`)
	validWatchSecretRegex      = regexp.MustCompile(`^[A-Za-z0-9._~+/-]{1,256}$`)
	validTelegramBotTokenRegex = regexp.MustCompile(`^[0-9]{1,20}:[A-Za-z0-9_-]{1,128}$`)
	validTelegramChatIDRegex   = regexp.MustCompile(`^(-?[0-9]{1,32}|@[A-Za-z0-9_]{3,64})$`)
	validWeatherCityRegex      = regexp.MustCompile(`^[\p{L}\p{N} .,'-]{1,100}$`)
	validDigestTimeRegex       = regexp.MustCompile(`^([01][0-9]|2[0-3]):[0-5][0-9]$`)
	validWatchNodeNameRegex    = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)
)

func hasControlOrYAMLUnsafeChars(s string) bool {
	return strings.ContainsAny(s, "\r\n\x00\"\\$`")
}

func isValidWatchHost(host string) bool {
	return host != "" && !hasControlOrYAMLUnsafeChars(host) && validWatchHostRegex.MatchString(host)
}

func sanitizeWatchNodeName(name string) string {
	trimmed := strings.TrimSpace(name)
	if !validWatchNodeNameRegex.MatchString(trimmed) {
		return "allod-node"
	}
	return trimmed
}

func validateSentinelConfig(cfg *state.SentinelConfigRecord) error {
	if cfg == nil {
		return fmt.Errorf("configurazione sentinella mancante")
	}

	cfg.Mode = strings.ToLower(strings.TrimSpace(cfg.Mode))
	cfg.VPSHost = strings.TrimSpace(cfg.VPSHost)
	cfg.SecretToken = strings.TrimSpace(cfg.SecretToken)
	cfg.TelegramBotToken = strings.TrimSpace(cfg.TelegramBotToken)
	cfg.TelegramChatID = strings.TrimSpace(cfg.TelegramChatID)
	cfg.WeatherCity = strings.TrimSpace(cfg.WeatherCity)
	cfg.DigestTime = strings.TrimSpace(cfg.DigestTime)
	cfg.VPSSetupKey = strings.TrimSpace(cfg.VPSSetupKey)

	switch cfg.Mode {
	case "", "push", "mesh", "receiver", "poller":
	default:
		return fmt.Errorf("modalità sentinella non valida: %q", cfg.Mode)
	}

	if cfg.VPSHost != "" && !isValidWatchHost(cfg.VPSHost) {
		return fmt.Errorf("vps_host non valido")
	}
	if cfg.VPSPort < 0 || cfg.VPSPort > 65535 {
		return fmt.Errorf("vps_port fuori intervallo (0-65535)")
	}
	if cfg.PushIntervalSeconds < 0 || cfg.PushIntervalSeconds > 86400 {
		return fmt.Errorf("push_interval_seconds fuori intervallo (0-86400)")
	}
	if cfg.DownThresholdSeconds < 0 || cfg.DownThresholdSeconds > 86400 {
		return fmt.Errorf("down_threshold_seconds fuori intervallo (0-86400)")
	}

	if cfg.SecretToken != "" && (hasControlOrYAMLUnsafeChars(cfg.SecretToken) || !validWatchSecretRegex.MatchString(cfg.SecretToken)) {
		return fmt.Errorf("secret_token contiene caratteri non consentiti")
	}
	if cfg.TelegramBotToken != "" && (hasControlOrYAMLUnsafeChars(cfg.TelegramBotToken) || !validTelegramBotTokenRegex.MatchString(cfg.TelegramBotToken)) {
		return fmt.Errorf("telegram_bot_token non valido")
	}
	if cfg.TelegramChatID != "" && (hasControlOrYAMLUnsafeChars(cfg.TelegramChatID) || !validTelegramChatIDRegex.MatchString(cfg.TelegramChatID)) {
		return fmt.Errorf("telegram_chat_id non valido")
	}
	if cfg.WeatherCity != "" && (hasControlOrYAMLUnsafeChars(cfg.WeatherCity) || !validWeatherCityRegex.MatchString(cfg.WeatherCity)) {
		return fmt.Errorf("weather_city contiene caratteri non consentiti")
	}
	if cfg.DigestTime != "" && !validDigestTimeRegex.MatchString(cfg.DigestTime) {
		return fmt.Errorf("digest_time non valido (atteso HH:MM)")
	}
	if cfg.VPSSetupKey != "" && (hasControlOrYAMLUnsafeChars(cfg.VPSSetupKey) || !validWatchSecretRegex.MatchString(cfg.VPSSetupKey)) {
		return fmt.Errorf("vps_setup_key contiene caratteri non consentiti")
	}

	return nil
}

// buildWatchTelegramTestBlock generates the shell confirmation block in Go so no
// Telegram credentials are interpolated into shell conditionals.
func buildWatchTelegramTestBlock(tgEnabled bool) string {
	if !tgEnabled {
		return ""
	}
	return "# Notifica Telegram\n" +
		`echo "💬 Invio messaggio di conferma su Telegram..."` + "\n" +
		"/usr/local/bin/allod-watch test-telegram -c /etc/allod/watch.yaml || true\n"
}
