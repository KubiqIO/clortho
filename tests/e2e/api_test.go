//go:build e2e

package e2e_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"clortho/internal/models"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

const owner = "e2e-owner"

type catalog struct {
	group    models.ProductGroup
	product  models.Product
	features []models.Feature
	releases []models.Release
}

func TestContainerAPI(t *testing.T) {
	f := startInstance(t)
	if !t.Run("fresh_database_and_health", func(t *testing.T) {
		health := decode[map[string]string](t, f.call(t, "GET", "/health", nil, 200))
		require.Equal(t, "ok", health["status"])
		for _, path := range []string{
			"/admin/products", "/admin/product-groups", "/admin/features", "/admin/features/global",
			"/admin/releases", "/admin/releases/global", "/admin/keys", "/admin/logs/admin-actions",
		} {
			list := decode[models.PaginatedList[json.RawMessage]](t, f.call(t, "GET", path, nil, 200))
			require.NotNil(t, list.Items, path)
			require.Empty(t, list.Items, path)
			require.Zero(t, list.TotalCount, path)
		}
		stats := decode[models.DashboardStats](t, f.call(t, "GET", "/admin/stats", nil, 200))
		require.Zero(t, stats.TotalProducts)
		require.Zero(t, stats.TotalLicenses)
		require.Zero(t, stats.TotalLicenseChecks)
		require.Zero(t, stats.TotalAdminActions)
	}) {
		return
	}

	t.Run("authentication_on_every_admin_route", func(t *testing.T) { testAuthentication(t, f) })
	t.Run("request_validation", func(t *testing.T) { testRequestValidation(t, f) })
	var resources catalog
	if !t.Run("catalog_CRUD_and_filters", func(t *testing.T) { resources = testCatalog(t, f) }) {
		return
	}
	var key string
	if !t.Run("license_lifecycle_and_checks", func(t *testing.T) { key = testLicenses(t, f, resources) }) {
		return
	}
	t.Run("IP_policies", func(t *testing.T) { testIPPolicies(t, f, resources) })
	t.Run("logs_and_dashboard", func(t *testing.T) { testLogsAndStats(t, f, resources, key) })
	t.Run("restart_preserves_data_and_signing_keys", func(t *testing.T) {
		before := f.getLicense(t, key)
		ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancel()
		timeout := time.Second
		require.NoError(t, f.app.Stop(ctx, &timeout))
		require.NoError(t, f.app.Start(ctx))
		f.refreshURL(t)
		after := f.getLicense(t, key)
		require.Equal(t, before, after)
		f.check(t, key, "?feature=PRO&version=2.0.0", true, "")
		product := decode[models.Product](t, f.call(t, "GET", "/admin/products/"+resources.product.ID.String(), nil, 200))
		require.Equal(t, resources.product.Name, product.Name)
	})
	t.Run("rate_limits", func(t *testing.T) {
		limited := *f
		limited.startApp(t, true)
		// Admin and public checks have separate per-IP buckets. Health must
		// remain available when either bucket is exhausted.
		for range 2 {
			limited.call(t, "GET", "/admin/products", nil, 200)
		}
		limited.call(t, "GET", "/admin/products", nil, 429)
		for range 2 {
			limited.check(t, key, "", true, "")
		}
		limited.call(t, "GET", "/check", nil, 429, licenseHeader(key))
		limited.call(t, "GET", "/health", nil, 200)
		limited.call(t, "GET", "/admin/products", nil, 200, map[string]string{"X-Forwarded-For": "198.51.100.11"})
	})
	t.Run("database_outage_is_retryable", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancel()
		timeout := time.Second
		require.NoError(t, f.db.Stop(ctx, &timeout))
		defer func() {
			require.NoError(t, f.db.Start(ctx))
			// The container can start before the API can query PostgreSQL again.
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.baseURL+"/admin/products", nil)
			require.NoError(t, err)
			req.Header.Set("Authorization", f.auth)
			require.Eventually(t, func() bool {
				resp, err := f.client.Do(req)
				if err != nil {
					return false
				}
				resp.Body.Close()
				return resp.StatusCode == http.StatusOK
			}, 30*time.Second, 250*time.Millisecond, "API did not recover after database restart")
		}()
		result := decode[map[string]any](t, f.call(t, "GET", "/check", nil, 503, licenseHeader(key)))
		require.Equal(t, "License validation service unavailable", result["error"])
		require.NotContains(t, result, "valid")
	})
	t.Run("catalog_deletion", func(t *testing.T) { testCatalogDeletion(t, f, resources) })
}

func testAuthentication(t *testing.T, f *instance) {
	id := uuid.NewString()
	routes := []struct{ method, path string }{
		{"GET", "/admin/stats"},
		{"GET", "/admin/keys"}, {"POST", "/admin/keys"}, {"PUT", "/admin/keys"},
		{"DELETE", "/admin/keys"}, {"DELETE", "/admin/keys/purge"},
		{"GET", "/admin/logs/license-checks"}, {"GET", "/admin/logs/admin-actions"},
	}
	for _, resource := range []string{"products", "product-groups", "features", "releases"} {
		path := "/admin/" + resource
		routes = append(routes,
			struct{ method, path string }{"GET", path},
			struct{ method, path string }{"POST", path},
			struct{ method, path string }{"GET", path + "/" + id},
			struct{ method, path string }{"PUT", path + "/" + id},
			struct{ method, path string }{"DELETE", path + "/" + id},
		)
	}
	routes = append(routes, struct{ method, path string }{"GET", "/admin/features/global"},
		struct{ method, path string }{"GET", "/admin/releases/global"})
	for _, route := range routes {
		t.Run(route.method+"_"+route.path, func(t *testing.T) {
			response := decode[map[string]string](t, f.call(t, route.method, route.path, map[string]any{}, 401,
				map[string]string{"Authorization": ""}))
			require.Equal(t, "Authorization header required", response["error"])
		})
	}
	nonHMAC, err := jwt.NewWithClaims(jwt.SigningMethodEdDSA, jwt.MapClaims{
		"exp": time.Now().Add(time.Hour).Unix(),
	}).SignedString(f.privateKey)
	require.NoError(t, err)
	for _, auth := range []string{
		"Basic invalid", "Bearer malformed", adminToken(t, "wrong-secret", time.Now().Add(time.Hour)),
		adminToken(t, f.secret, time.Now().Add(-time.Hour)), "Bearer " + nonHMAC,
	} {
		f.call(t, "GET", "/admin/products", nil, 401, map[string]string{"Authorization": auth})
	}
}

func testRequestValidation(t *testing.T, f *instance) {
	for _, path := range []string{"products", "product-groups", "features", "releases", "keys"} {
		f.call(t, "POST", "/admin/"+path, map[string]any{}, 400)
	}
	for _, method := range []string{"PUT", "DELETE"} {
		f.call(t, method, "/admin/keys", map[string]any{}, 400)
	}
	f.call(t, "DELETE", "/admin/keys/purge", nil, 400)
	f.call(t, "GET", "/check", nil, 400)
	for _, path := range []string{"products", "product-groups", "features", "releases"} {
		f.call(t, "GET", "/admin/"+path+"/"+uuid.NewString(), nil, 404)
	}
	for _, path := range []string{"products", "product-groups", "features", "features/global", "releases", "releases/global", "keys"} {
		list := decode[models.PaginatedList[json.RawMessage]](t,
			f.call(t, "GET", "/admin/"+path+"?page=-1&limit=0", nil, 200))
		require.Equal(t, 1, list.Page)
		require.Equal(t, 10, list.Limit)
	}
	f.call(t, "GET", "/admin/logs/license-checks", nil, 400)
	f.call(t, "GET", "/admin/logs/license-checks?license_key=unknown&status_code=invalid", nil, 400)
	f.call(t, "GET", "/admin/stats?duration=invalid", nil, 400)
}

func testCatalog(t *testing.T, f *instance) catalog {
	group := decode[models.ProductGroup](t, f.call(t, "POST", "/admin/product-groups", map[string]any{
		"name": "E2E group", "owner_id": owner, "license_prefix": "GROUP",
		"license_separator": "_", "license_charset": "A-Z,0-9", "license_length": 16,
	}, 201))
	require.NotEqual(t, uuid.Nil, group.ID)
	groupPath := "/admin/product-groups/" + group.ID.String()
	f.call(t, "PUT", groupPath, map[string]any{"description": "Updated group", "license_length": 18}, 200)
	group = decode[models.ProductGroup](t, f.call(t, "GET", groupPath, nil, 200))
	require.Equal(t, "Updated group", group.Description)
	require.Equal(t, 18, group.LicenseLength)
	product := decode[models.Product](t, f.call(t, "POST", "/admin/products", map[string]any{
		"name": "E2E product", "owner_id": owner, "product_group_id": group.ID,
	}, 201))
	require.NotEqual(t, uuid.Nil, product.ID)
	productPath := "/admin/products/" + product.ID.String()
	f.call(t, "PUT", productPath, map[string]any{"name": "Updated product", "description": "Updated description"}, 200)
	product = decode[models.Product](t, f.call(t, "GET", productPath, nil, 200))
	require.Equal(t, "Updated product", product.Name)
	require.Equal(t, "Updated description", product.Description)
	expanded := decode[struct {
		Group models.ProductGroup `json:"group"`
	}](t,
		f.call(t, "GET", productPath+"?include=group", nil, 200))
	require.Equal(t, group.ID, expanded.Group.ID)

	c := catalog{group: group, product: product}
	for i, scope := range []map[string]any{{}, {"product_group_id": group.ID}, {"product_id": product.ID}} {
		scope["owner_id"] = owner
		scope["name"] = []string{"Global feature", "Group feature", "Product feature"}[i]
		scope["code"] = []string{"GLOBAL", "GROUP", "PRO"}[i]
		feature := decode[models.Feature](t, f.call(t, "POST", "/admin/features", scope, 201))
		require.NotEqual(t, uuid.Nil, feature.ID)
		path := "/admin/features/" + feature.ID.String()
		f.call(t, "PUT", path, map[string]any{"name": feature.Name, "code": feature.Code, "description": "Updated feature"}, 200)
		feature = decode[models.Feature](t, f.call(t, "GET", path, nil, 200))
		require.Equal(t, "Updated feature", feature.Description)
		c.features = append(c.features, feature)

		delete(scope, "name")
		delete(scope, "code")
		scope["version"] = "initial"
		release := decode[models.Release](t, f.call(t, "POST", "/admin/releases", scope, 201))
		require.NotEqual(t, uuid.Nil, release.ID)
		path = "/admin/releases/" + release.ID.String()
		version := []string{"global-1.0", "group-1.0", "2.0.0"}[i]
		f.call(t, "PUT", path, map[string]any{"version": version}, 200)
		release = decode[models.Release](t, f.call(t, "GET", path, nil, 200))
		require.Equal(t, version, release.Version)
		c.releases = append(c.releases, release)
	}
	for _, resource := range []string{"products", "product-groups", "features", "releases"} {
		path := "/admin/" + resource
		count := 1
		if resource == "features" || resource == "releases" {
			count = 3
		}
		list := decode[models.PaginatedList[json.RawMessage]](t,
			f.call(t, "GET", path+"?owner_id="+owner+"&limit=1", nil, 200))
		require.Equal(t, count, list.TotalCount)
		require.Equal(t, count, list.TotalPages)
		require.Len(t, list.Items, 1)
		page := decode[models.PaginatedList[json.RawMessage]](t,
			f.call(t, "GET", path+"?owner_id="+owner+"&limit=1&page=2", nil, 200))
		require.Equal(t, count, page.TotalCount)
		require.Equal(t, 2, page.Page)
		if count > 1 {
			require.Len(t, page.Items, 1)
			require.NotEqual(t, string(list.Items[0]), string(page.Items[0]))
		} else {
			require.Empty(t, page.Items)
		}
		empty := decode[models.PaginatedList[json.RawMessage]](t,
			f.call(t, "GET", path+"?owner_id=another-owner", nil, 200))
		require.Zero(t, empty.TotalCount)
		require.Empty(t, empty.Items)
	}
	for i, filter := range []string{"/global", "?product_group_id=" + group.ID.String(), "?product_id=" + product.ID.String()} {
		features := decode[models.PaginatedList[models.Feature]](t,
			f.call(t, "GET", "/admin/features"+filter, nil, 200))
		require.Equal(t, 1, features.TotalCount)
		require.Len(t, features.Items, 1)
		require.Equal(t, c.features[i].ID, features.Items[0].ID)
		releases := decode[models.PaginatedList[models.Release]](t,
			f.call(t, "GET", "/admin/releases"+filter, nil, 200))
		require.Equal(t, 1, releases.TotalCount)
		require.Len(t, releases.Items, 1)
		require.Equal(t, c.releases[i].ID, releases.Items[0].ID)
	}
	return c
}

func testCatalogDeletion(t *testing.T, f *instance, c catalog) {
	for _, feature := range c.features {
		path := "/admin/features/" + feature.ID.String()
		f.call(t, "DELETE", path, nil, 200)
		f.call(t, "GET", path, nil, 404)
	}
	for _, release := range c.releases {
		path := "/admin/releases/" + release.ID.String()
		f.call(t, "DELETE", path, nil, 200)
		f.call(t, "GET", path, nil, 404)
	}
	// Deleting a group detaches its products without deleting them.
	path := "/admin/product-groups/" + c.group.ID.String()
	f.call(t, "DELETE", path, nil, 200)
	f.call(t, "GET", path, nil, 404)
	product := decode[models.Product](t, f.call(t, "GET", "/admin/products/"+c.product.ID.String(), nil, 200))
	require.Nil(t, product.ProductGroupID)
	// Use a product without check logs for product deletion; check logs retain
	// a reference to their product for audit history.
	product = decode[models.Product](t, f.call(t, "POST", "/admin/products", map[string]any{"name": "Disposable"}, 201))
	license := f.createLicense(t, product.ID, map[string]any{})
	path = "/admin/products/" + product.ID.String()
	f.call(t, "DELETE", path, nil, 200)
	f.call(t, "GET", path, nil, 404)
	f.call(t, "GET", "/admin/keys", nil, 404, licenseHeader(license.Key))
}
