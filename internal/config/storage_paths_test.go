package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func configWithStoragePaths(adminPath, sqlitePath string) Config {
	cfg := Default()
	cfg.Admin.ConfigPath = adminPath
	cfg.SQLite.Path = sqlitePath
	return cfg
}

func TestValidateRejectsAdminConfigPathCollidingWithSQLite(t *testing.T) {
	t.Run("both paths do not exist", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "shared-state")
		err := configWithStoragePaths(path, path).Validate()
		require.Error(t, err)
		assert.ErrorContains(t, err, "admin.config_path")
		assert.ErrorContains(t, err, "SQLite path")
	})

	t.Run("sqlite file already exists", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "quota.db")
		require.NoError(t, os.WriteFile(path, []byte("sqlite"), 0o600))
		err := configWithStoragePaths(path, path).Validate()
		require.Error(t, err)
		assert.ErrorContains(t, err, "admin.config_path")
	})

	t.Run("same target through a directory symlink", func(t *testing.T) {
		root := t.TempDir()
		realDir := filepath.Join(root, "real")
		require.NoError(t, os.Mkdir(realDir, 0o700))
		linkDir := filepath.Join(root, "link")
		require.NoError(t, os.Symlink(realDir, linkDir))

		sqlitePath := filepath.Join(realDir, "quota.db")
		adminPath := filepath.Join(linkDir, "quota.db")
		err := configWithStoragePaths(adminPath, sqlitePath).Validate()
		require.Error(t, err)
		assert.ErrorContains(t, err, "admin.config_path")
	})

	t.Run("admin path is a symlink to an existing sqlite file", func(t *testing.T) {
		root := t.TempDir()
		sqlitePath := filepath.Join(root, "quota.db")
		require.NoError(t, os.WriteFile(sqlitePath, []byte("sqlite"), 0o600))
		adminPath := filepath.Join(root, "operator.json")
		require.NoError(t, os.Symlink(sqlitePath, adminPath))

		err := configWithStoragePaths(adminPath, sqlitePath).Validate()
		require.Error(t, err)
		assert.ErrorContains(t, err, "admin.config_path")
	})

	for _, sidecar := range []string{"-wal", "-shm"} {
		t.Run("sqlite sidecar "+sidecar, func(t *testing.T) {
			root := t.TempDir()
			sqlitePath := filepath.Join(root, "quota.db")
			err := configWithStoragePaths(sqlitePath+sidecar, sqlitePath).Validate()
			require.Error(t, err)
			assert.ErrorContains(t, err, "admin.config_path")
		})
	}
}

func TestValidateAllowsDistinctAdminAndSQLitePaths(t *testing.T) {
	root := t.TempDir()
	cfg := configWithStoragePaths(
		filepath.Join(root, "operator.json"),
		filepath.Join(root, "quota.db"),
	)
	require.NoError(t, cfg.Validate())
}

func TestLoadRejectsAdminConfigPathEqualToSQLitePath(t *testing.T) {
	cleanEnv(t)
	path := filepath.Join(t.TempDir(), "shared-state")
	t.Setenv("QUOTA_ROUTER_ADMIN__CONFIG_PATH", path)
	t.Setenv("QUOTA_ROUTER_SQLITE__PATH", path)

	_, err := Load()
	require.Error(t, err)
	assert.ErrorContains(t, err, "admin.config_path")
}
