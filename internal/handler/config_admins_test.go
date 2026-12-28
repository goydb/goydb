package handler

import (
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/goydb/goydb/internal/adapter/logger"
	"github.com/goydb/goydb/pkg/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestConfigAdmins_CanLogIn(t *testing.T) {
	_, base := setupUsers(t)
	config := base + "/_config/admins/carol"

	code, _, _ := rawAs(t, "carol", "s3cret", "GET", base+"/_config", "")
	require.Equal(t, http.StatusUnauthorized, code)

	code, _, _ = rawAs(t, "admin", "secret", "PUT", config, `""`)
	assert.Equal(t, http.StatusBadRequest, code, "empty password")

	code, _, _ = rawAs(t, "admin", "secret", "PUT", config, `"s3cret"`)
	require.Equal(t, http.StatusOK, code)
	code, _, body := rawAs(t, "carol", "s3cret", "GET", config, "")
	require.Equal(t, http.StatusOK, code)
	assert.Contains(t, body, "-pbkdf2-")
	assert.NotContains(t, body, "s3cret")
	hash := strings.Trim(strings.TrimSpace(body), `"`)

	for _, password := range []string{"", "wrong", hash} {
		code, _, _ = rawAs(t, "carol", password, "GET", config, "")
		assert.Equal(t, http.StatusUnauthorized, code, password)
	}

	// Log in with a cookie, it's no longer valid once the admin is removed.
	jar, err := cookiejar.New(nil)
	require.NoError(t, err)
	client := http.Client{Jar: jar}
	resp, err := client.PostForm(base+"/_session", url.Values{"name": {"carol"}, "password": {"s3cret"}})
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	status := func() int {
		resp, err := client.Get(base + "/_config")
		require.NoError(t, err)
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	assert.Equal(t, http.StatusOK, status())

	code, _, _ = rawAs(t, "admin", "secret", "DELETE", config, "")
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, http.StatusUnauthorized, status())
	code, _, _ = rawAs(t, "carol", "s3cret", "GET", base+"/_config", "")
	assert.Equal(t, http.StatusUnauthorized, code)

	// An already hashed password is stored unchanged.
	code, _, _ = rawAs(t, "admin", "secret", "PUT", config, `"`+hash+`"`)
	require.Equal(t, http.StatusOK, code)
	code, _, _ = rawAs(t, "carol", "s3cret", "GET", base+"/_config", "")
	assert.Equal(t, http.StatusOK, code)
}

func TestConfigStore_HashesPlaintextAdminsOnLoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), "_config.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"admins":{"carol":"s3cret","empty":""}}`), 0o600))

	hash, ok := NewConfigStore(path, logger.NewNoLog()).Get("admins", "carol")
	require.True(t, ok)
	assert.True(t, model.VerifyAdminPassword(hash, "s3cret"))

	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.NotContains(t, string(data), "s3cret")
	reloaded, _ := NewConfigStore(path, logger.NewNoLog()).Get("admins", "carol")
	assert.Equal(t, hash, reloaded, "must not be hashed again")
	assert.False(t, model.VerifyAdminPassword("", ""))
}
