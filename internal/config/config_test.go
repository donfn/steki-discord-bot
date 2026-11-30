package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func setRequired(t *testing.T, secret string) {
	t.Helper()
	t.Setenv("DISCORD_TOKEN", "token")
	t.Setenv("PUBLIC_URL", "https://steki.example")
	t.Setenv("INTERNAL_SECRET", strings.Repeat("i", MinSecretLen))
	t.Setenv("BUCKET_ENDPOINT", "https://s3.example")
	t.Setenv("BUCKET_NAME", "b")
	t.Setenv("BUCKET_ACCESS_KEY_ID", "k")
	t.Setenv("BUCKET_SECRET_ACCESS_KEY", "s")
	t.Setenv("REGISTRATION_URL", "http://registration:8081")
	t.Setenv("MODERATION_URL", "http://moderation:8081")
	t.Setenv("WEB_URL", "http://web:8081")
	t.Setenv("JWT_SECRET", secret)
}

// Every link and token is signed from JWT_SECRET, so a short one is refused
// at start-up rather than warned about.
func TestShortJWTSecretIsRefused(t *testing.T) {
	for _, secret := range []string{"secret", strings.Repeat("a", MinSecretLen-1)} {
		setRequired(t, secret)
		if _, err := LoadWeb(); err == nil || !strings.Contains(err.Error(), "JWT_SECRET") {
			t.Errorf("Load accepted a %d character secret: %v", len(secret), err)
		}
	}
	setRequired(t, strings.Repeat("a", MinSecretLen))
	if _, err := LoadWeb(); err != nil {
		t.Errorf("Load refused a %d character secret: %v", MinSecretLen, err)
	}
}

func TestLoadDotEnv(t *testing.T) {
	dir := t.TempDir()
	envPath := filepath.Join(dir, ".env")
	content := strings.Join([]string{
		"# leading comment",
		"",
		"   # indented comment",
		"DOTENV_PLAIN=hello",
		"DOTENV_INLINE=value # inline comment",
		"DOTENV_URL=https://example.com/#frag",
		"export DOTENV_EXPORTED=from-export",
		`DOTENV_SINGLE='single "quoted" \n literal' # comment`,
		`DOTENV_DOUBLE="line1\nline2\t\"quoted\"\\end" # comment`,
		"DOTENV_EMPTY=",
		"DOTENV_EXISTING=from-file",
		"MALFORMED_LINE_WITHOUT_EQUALS",
		"=missing-key",
	}, "\n")
	if err := os.WriteFile(envPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	keys := []string{
		"DOTENV_PLAIN", "DOTENV_INLINE", "DOTENV_URL", "DOTENV_EXPORTED",
		"DOTENV_SINGLE", "DOTENV_DOUBLE", "DOTENV_EMPTY", "DOTENV_EXISTING",
	}
	for _, k := range keys {
		t.Setenv(k, "")
		os.Unsetenv(k)
	}
	t.Setenv("DOTENV_EXISTING", "already-set")

	if err := loadDotEnv(envPath); err != nil {
		t.Fatalf("loadDotEnv failed: %v", err)
	}

	want := map[string]string{
		"DOTENV_PLAIN":    "hello",
		"DOTENV_INLINE":   "value",
		"DOTENV_URL":      "https://example.com/#frag",
		"DOTENV_EXPORTED": "from-export",
		"DOTENV_SINGLE":   `single "quoted" \n literal`,
		"DOTENV_DOUBLE":   "line1\nline2\t\"quoted\"\\end",
		"DOTENV_EMPTY":    "",
		"DOTENV_EXISTING": "already-set",
	}
	for k, w := range want {
		got, ok := os.LookupEnv(k)
		if !ok || got != w {
			t.Errorf("%s = (%q, %v), want (%q, true)", k, got, ok, w)
		}
	}

	if err := loadDotEnv(filepath.Join(dir, "missing.env")); !os.IsNotExist(err) {
		t.Errorf("missing file err = %v, want os.IsNotExist", err)
	}
}
