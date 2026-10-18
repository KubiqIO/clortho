//go:build e2e

package e2e_test

import (
	"crypto/ed25519"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"clortho/internal/models"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

type checkResponse struct {
	Valid     *bool      `json:"valid"`
	Reason    string     `json:"reason"`
	ExpiresAt *time.Time `json:"expires_at"`
	Token     string     `json:"token"`
}

func (f *instance) createLicense(t *testing.T, product uuid.UUID, options map[string]any) models.License {
	t.Helper()
	body := map[string]any{"product_id": product, "type": "perpetual", "owner_id": owner}
	for key, value := range options {
		body[key] = value
	}
	license := decode[models.License](t, f.call(t, "POST", "/admin/keys", body, 201))
	require.NotEqual(t, uuid.Nil, license.ID)
	require.NotEmpty(t, license.Key)
	require.Equal(t, models.LicenseStatusActive, license.Status)
	require.Equal(t, product, license.ProductID)
	return license
}

func (f *instance) getLicense(t *testing.T, key string) models.License {
	t.Helper()
	return decode[models.License](t, f.call(t, "GET", "/admin/keys", nil, 200, licenseHeader(key)))
}

func (f *instance) updateLicense(t *testing.T, key string, body map[string]any) models.License {
	t.Helper()
	return decode[models.License](t, f.call(t, "PUT", "/admin/keys", body, 200, licenseHeader(key)))
}

func (f *instance) check(t *testing.T, key, query string, valid bool, reason string, headers ...map[string]string) jwt.MapClaims {
	t.Helper()
	headers = append([]map[string]string{licenseHeader(key)}, headers...)
	result := decode[checkResponse](t, f.call(t, "GET", "/check"+query, nil, 200, headers...))
	require.NotNil(t, result.Valid, "valid must be present")
	require.Equal(t, valid, *result.Valid)
	require.Equal(t, reason, result.Reason)
	require.NotEmpty(t, result.Token)
	// Expired licenses still return signed invalid verdicts. Verify the
	// signature without rejecting their expired exp claim, then inspect it.
	token, err := jwt.Parse(result.Token, func(*jwt.Token) (any, error) { return f.publicKey, nil },
		jwt.WithValidMethods([]string{"EdDSA"}), jwt.WithoutClaimsValidation())
	require.NoError(t, err)
	require.True(t, token.Valid)
	claims, ok := token.Claims.(jwt.MapClaims)
	require.True(t, ok)
	require.Equal(t, key, claims["sub"])
	require.Equal(t, "clortho", claims["iss"])
	require.Equal(t, valid, claims["valid"])
	iat, err := claims.GetIssuedAt()
	require.NoError(t, err)
	require.NotNil(t, iat)
	require.WithinDuration(t, time.Now(), iat.Time, 30*time.Second)
	if result.ExpiresAt == nil {
		require.NotContains(t, claims, "exp")
	} else {
		require.Equal(t, float64(result.ExpiresAt.Unix()), claims["exp"])
	}
	// The offline token must be independently verifiable with the configured
	// public key, and a different public key must not accept it.
	otherKey, _, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	_, err = jwt.Parse(result.Token, func(*jwt.Token) (any, error) { return otherKey, nil }, jwt.WithoutClaimsValidation())
	require.Error(t, err)
	if valid {
		_, err := jwt.Parse(result.Token, func(*jwt.Token) (any, error) { return f.publicKey, nil },
			jwt.WithValidMethods([]string{"EdDSA"}), jwt.WithIssuer("clortho"), jwt.WithSubject(key))
		require.NoError(t, err, "valid license token must pass normal offline validation")
	}
	return claims
}

func testLicenses(t *testing.T, f *instance, c catalog) string {
	license := f.createLicense(t, c.product.ID, map[string]any{
		"feature_codes": []string{"GROUP", "PRO"}, "release_versions": []string{"group-1.0", "2.0.0"},
	})
	require.Regexp(t, `^GROUP_[A-Z0-9]{18}$`, license.Key, "inherit the group's key settings")
	saved := f.getLicense(t, license.Key)
	require.ElementsMatch(t, []string{"GROUP", "PRO"}, saved.Features)
	require.ElementsMatch(t, []string{"group-1.0", "2.0.0"}, saved.Releases)
	claims := f.check(t, license.Key, "?feature=PRO&version=2.0.0", true, "")
	require.ElementsMatch(t, []any{"GROUP", "PRO"}, claims["features"])
	require.NotContains(t, claims, "reported_usage")
	require.NotContains(t, claims, "nonce")
	f.check(t, license.Key, "?feature=GROUP&version=group-1.0", true, "")
	f.check(t, license.Key, "?feature=missing", false, "Feature not enabled: missing")
	f.check(t, license.Key, "?version=99.0", false, "License not valid for version 99.0")

	t.Run("signed_usage_echoes", func(t *testing.T) {
		claims := f.check(t, license.Key,
			"?usage.nodes=12&usage.nodes=999&usage.empty=&usage.name=%E7%8C%AB&nonce=e2e-nonce&ignored=1&usage.=bad", true, "")
		require.Equal(t, "e2e-nonce", claims["nonce"])
		require.Equal(t, map[string]any{"nodes": "12", "empty": "", "name": "猫"}, claims["reported_usage"])
		require.NotContains(t, claims, "ignored")
		query := url.Values{"nonce": {strings.Repeat("n", 65)}, "usage.long": {strings.Repeat("猫", 70)}}
		query.Set("usage."+strings.Repeat("k", 65), "drop")
		claims = f.check(t, license.Key, "?"+query.Encode(), true, "")
		require.NotContains(t, claims, "nonce")
		require.Equal(t, map[string]any{"long": strings.Repeat("猫", 64)}, claims["reported_usage"])
		query = url.Values{}
		for i := range 35 {
			query.Set(fmt.Sprintf("usage.key%02d", i), "1")
		}
		claims = f.check(t, license.Key, "?"+query.Encode(), true, "")
		usage := claims["reported_usage"].(map[string]any)
		require.Len(t, usage, 32)
		require.Contains(t, usage, "key31")
		require.NotContains(t, usage, "key32")
	})

	t.Run("updates_revoke_reactivate_and_purge", func(t *testing.T) {
		key := f.createLicense(t, c.product.ID, map[string]any{"prefix": "OVERRIDE", "length": 8}).Key
		require.Regexp(t, `^OVERRIDE_[A-Z0-9]{8}$`, key)
		f.check(t, key, "?version=anything", true, "")
		f.check(t, key, "?feature=PRO", false, "Feature not enabled: PRO")
		f.updateLicense(t, key, map[string]any{"feature_codes": []string{"PRO"}, "release_versions": []string{"2.0.0"}})
		f.check(t, key, "?feature=PRO&version=2.0.0", true, "")
		f.updateLicense(t, key, map[string]any{"feature_codes": []string{}, "release_versions": []string{}})
		require.Empty(t, f.getLicense(t, key).Features)
		require.Empty(t, f.getLicense(t, key).Releases)
		f.check(t, key, "?feature=PRO", false, "Feature not enabled: PRO")
		f.check(t, key, "?version=anything", true, "")
		f.call(t, "DELETE", "/admin/keys", nil, 200, licenseHeader(key))
		require.Equal(t, models.LicenseStatusRevoked, f.getLicense(t, key).Status)
		f.check(t, key, "", false, "License is revoked")
		f.updateLicense(t, key, map[string]any{"status": "active"})
		f.check(t, key, "", true, "")
		f.call(t, "DELETE", "/admin/keys/purge", nil, 200, licenseHeader(key))
		f.call(t, "GET", "/admin/keys", nil, 404, licenseHeader(key))
		f.call(t, "GET", "/check", nil, 404, licenseHeader(key))
		f.call(t, "DELETE", "/admin/keys", nil, 404, licenseHeader(key))
		f.call(t, "DELETE", "/admin/keys/purge", nil, 404, licenseHeader(key))
		f.call(t, "PUT", "/admin/keys", map[string]any{"status": "active"}, 404, licenseHeader(key))
	})

	t.Run("timed_and_trial_expiration", func(t *testing.T) {
		for _, kind := range []string{"timed", "trial"} {
			key := f.createLicense(t, c.product.ID, map[string]any{"type": kind, "duration": "2d"}).Key
			saved := f.getLicense(t, key)
			require.Equal(t, models.LicenseType(kind), saved.Type)
			require.NotNil(t, saved.ExpiresAt)
			require.WithinDuration(t, time.Now().Add(48*time.Hour), *saved.ExpiresAt, 30*time.Second)
			f.check(t, key, "", true, "")
			f.updateLicense(t, key, map[string]any{"expires_at": time.Now().Add(-time.Hour)})
			f.check(t, key, "", false, "License has expired")
			f.updateLicense(t, key, map[string]any{"duration": "1w"})
			f.check(t, key, "", true, "")
		}
	})

	t.Run("custom_key_import_and_validation", func(t *testing.T) {
		imported := f.createLicense(t, c.product.ID, map[string]any{"key": "MIGRATED-EXISTING-KEY"})
		require.Equal(t, "MIGRATED-EXISTING-KEY", imported.Key)
		f.check(t, imported.Key, "", true, "")
		for _, tc := range []struct {
			options map[string]any
			status  int
		}{
			{map[string]any{"key": imported.Key}, 409},
			{map[string]any{"key": "has spaces"}, 400},
			{map[string]any{"key": "CUSTOM", "prefix": "CONFLICT"}, 400},
			{map[string]any{"key": "CUSTOM", "length": 10}, 400},
			{map[string]any{"duration": "bad"}, 400},
			{map[string]any{"duration": "1d", "expires_at": time.Now().Add(time.Hour)}, 400},
			{map[string]any{"product_id": uuid.NewString()}, 400},
		} {
			body := map[string]any{"product_id": c.product.ID, "type": "perpetual"}
			for key, value := range tc.options {
				body[key] = value
			}
			f.call(t, "POST", "/admin/keys", body, tc.status)
		}
	})
	list := decode[models.PaginatedList[models.License]](t,
		f.call(t, "GET", "/admin/keys?owner_id="+owner+"&limit=1", nil, 200))
	require.Greater(t, list.TotalCount, 1)
	require.Len(t, list.Items, 1)
	require.Equal(t, list.TotalCount, list.TotalPages)
	empty := decode[models.PaginatedList[models.License]](t,
		f.call(t, "GET", "/admin/keys?owner_id=another-owner", nil, 200))
	require.Empty(t, empty.Items)
	require.Zero(t, empty.TotalCount)
	all := decode[models.PaginatedList[models.License]](t,
		f.call(t, "GET", "/admin/keys?limit=100", nil, 200))
	var found bool
	for _, item := range all.Items {
		if item.Key == license.Key {
			found = true
			require.ElementsMatch(t, saved.Features, item.Features)
			require.ElementsMatch(t, saved.Releases, item.Releases)
		}
	}
	require.True(t, found)
	t.Run("product_key_settings_override_group", func(t *testing.T) {
		f.call(t, "PUT", "/admin/products/"+c.product.ID.String(), map[string]any{
			"license_prefix": "PRODUCT", "license_separator": ":", "license_charset": "0-9", "license_length": 6,
		}, 200)
		generated := f.createLicense(t, c.product.ID, map[string]any{})
		require.Regexp(t, `^PRODUCT:[0-9]{6}$`, generated.Key)
		overridden := f.createLicense(t, c.product.ID, map[string]any{"prefix": "REQUEST", "length": 10})
		require.Regexp(t, `^REQUEST:[0-9]{10}$`, overridden.Key)
	})
	return license.Key
}

func testIPPolicies(t *testing.T, f *instance, c catalog) {
	key := f.createLicense(t, c.product.ID, map[string]any{
		"allowed_ips": []string{"198.51.100.10"}, "allowed_networks": []string{"203.0.113.0/24"},
	}).Key
	f.check(t, key, "", true, "")
	f.check(t, key, "", true, "", map[string]string{"X-Forwarded-For": "203.0.113.42"})
	f.check(t, key, "", false, "IP address not allowed", map[string]string{"X-Forwarded-For": "192.0.2.1"})
	// A reported IP must not bypass a manually pinned allowlist.
	f.check(t, key, "?usage.ip=198.51.100.10", false, "IP address not allowed",
		map[string]string{"X-Forwarded-For": "192.0.2.1"})
	f.updateLicense(t, key, map[string]any{"ip_restrictions_disabled": true})
	f.check(t, key, "", true, "", map[string]string{"X-Forwarded-For": "192.0.2.1"})
	f.updateLicense(t, key, map[string]any{"ip_restrictions_disabled": false})
	f.check(t, key, "", false, "IP address not allowed", map[string]string{"X-Forwarded-For": "192.0.2.1"})

	productPath := "/admin/products/" + c.product.ID.String()
	f.call(t, "PUT", productPath, map[string]any{"ip_restrictions_disabled": true}, 200)
	f.check(t, key, "", true, "", map[string]string{"X-Forwarded-For": "192.0.2.1"})
	f.call(t, "PUT", productPath, map[string]any{"ip_restrictions_disabled": false}, 200)
	f.check(t, key, "", false, "IP address not allowed", map[string]string{"X-Forwarded-For": "192.0.2.1"})
	require.NotEmpty(t, f.getLicense(t, key).AllowedIPs, "policy toggles must preserve allowlists")

	// Inherit auto-registration from the group, then exercise the cap using
	// reported addresses, including repeated and IPv6 addresses.
	f.call(t, "PUT", "/admin/product-groups/"+c.group.ID.String(),
		map[string]any{"auto_allowed_ip": true, "auto_allowed_ip_limit": 2}, 200)
	auto := f.createLicense(t, c.product.ID, map[string]any{})
	require.True(t, auto.AutoAllowedIP)
	require.Equal(t, 2, auto.AutoAllowedIPLimit)
	for _, ip := range []string{"10.0.0.1", "10.0.0.1", "2001:db8::1"} {
		f.check(t, auto.Key, "?usage.ip="+url.QueryEscape(ip), true, "")
	}
	f.check(t, auto.Key, "?usage.ip=10.0.0.3", false, "IP address not allowed")
	allowed := f.getLicense(t, auto.Key).AllowedIPs
	require.Len(t, allowed, 2)
	require.Contains(t, strings.Join(allowed, ","), "10.0.0.1")
	require.Contains(t, strings.Join(allowed, ","), "2001:db8::1")
	f.updateLicense(t, auto.Key, map[string]any{"ip_restrictions_disabled": true})
	f.check(t, auto.Key, "?usage.ip=10.0.0.3", true, "")
	require.Equal(t, allowed, f.getLicense(t, auto.Key).AllowedIPs, "disabled policy must not consume IP slots")
	// Invalid reports fall back to the actual client address.
	fallback := f.createLicense(t, c.product.ID, map[string]any{"auto_allowed_ip_limit": 1})
	f.check(t, fallback.Key, "?usage.ip=invalid", true, "")
	require.Contains(t, strings.Join(f.getLicense(t, fallback.Key).AllowedIPs, ","), "198.51.100.10")
	override := f.createLicense(t, c.product.ID, map[string]any{"auto_allowed_ip": false})
	require.False(t, override.AutoAllowedIP)
	f.check(t, override.Key, "?usage.ip=10.0.0.99", true, "")
	require.Empty(t, f.getLicense(t, override.Key).AllowedIPs)
}

func testLogsAndStats(t *testing.T, f *instance, c catalog, key string) {
	// Logs are written asynchronously; poll their API instead of sleeping for
	// an arbitrary duration or reaching into the database.
	for _, filter := range []string{
		"license_key=" + key, "product_id=" + c.product.ID.String(), "product_group_id=" + c.group.ID.String(),
	} {
		var logs models.PaginatedList[models.LicenseCheckLog]
		require.Eventually(t, func() bool {
			logs = decode[models.PaginatedList[models.LicenseCheckLog]](t,
				f.call(t, "GET", "/admin/logs/license-checks?"+filter+"&status_code=200&limit=100", nil, 200))
			var valid, invalid bool
			for _, log := range logs.Items {
				valid = valid || log.ResponsePayload["valid"] == true
				invalid = invalid || log.ResponsePayload["valid"] == false
			}
			return len(logs.Items) >= 4 && valid && invalid
		}, 10*time.Second, 100*time.Millisecond, "valid and invalid checks must be logged: %s", filter)
		for _, log := range logs.Items {
			require.NotNil(t, log.ProductID)
			require.Equal(t, c.product.ID, *log.ProductID)
			require.Equal(t, 200, log.StatusCode)
			require.Equal(t, "clortho-e2e", log.UserAgent)
		}
	}
	missing := "NONEXISTENT-E2E"
	f.call(t, "GET", "/check", nil, 404, licenseHeader(missing))
	require.Eventually(t, func() bool {
		logs := decode[models.PaginatedList[models.LicenseCheckLog]](t,
			f.call(t, "GET", "/admin/logs/license-checks?license_key="+missing+"&status_code=404", nil, 200))
		return logs.TotalCount == 1 && logs.Items[0].ResponsePayload["error"] == "License not found"
	}, 10*time.Second, 100*time.Millisecond)

	require.Eventually(t, func() bool {
		logs := decode[models.PaginatedList[models.AdminLog]](t,
			f.call(t, "GET", "/admin/logs/admin-actions?owner_id="+owner+"&limit=100", nil, 200))
		var imported, revoked, purged bool
		for _, log := range logs.Items {
			require.NotNil(t, log.OwnerID)
			require.Equal(t, owner, *log.OwnerID)
			imported = imported || (log.Action == "GENERATE_LICENSE" && log.Details["imported_key"] == true)
			revoked = revoked || log.Action == "REVOKE_LICENSE"
			purged = purged || log.Action == "DELETE_LICENSE"
		}
		return imported && revoked && purged
	}, 10*time.Second, 100*time.Millisecond)
	licenses := decode[models.PaginatedList[models.License]](t, f.call(t, "GET", "/admin/keys", nil, 200))
	stats := decode[models.DashboardStats](t, f.call(t, "GET", "/admin/stats?duration=7d&owner_id="+owner, nil, 200))
	require.Equal(t, 1, stats.TotalProducts)
	require.Equal(t, licenses.TotalCount, stats.TotalLicenses)
	require.Greater(t, stats.TotalLicenseChecks, 0)
	require.Greater(t, stats.TotalLicenseCheckErrors, 0)
	require.Greater(t, stats.TotalAdminActions, 0)
	require.NotEmpty(t, stats.RecentAdminLogs)
	stats = decode[models.DashboardStats](t, f.call(t, "GET", "/admin/stats?owner_id=another-owner", nil, 200))
	require.Zero(t, stats.TotalProducts)
	require.Zero(t, stats.TotalLicenses)
	require.Zero(t, stats.TotalLicenseChecks)
	require.Zero(t, stats.TotalAdminActions)
}
