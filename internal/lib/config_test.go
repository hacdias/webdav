package lib

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func writeAndParseConfig(t *testing.T, content, extension string) *Config {
	tmpDir := t.TempDir()
	tmpFile := filepath.Join(tmpDir, "config"+extension)

	err := os.WriteFile(tmpFile, []byte(content), 0666)
	require.NoError(t, err)

	cfg, err := ParseConfig(tmpFile, nil)
	require.NoError(t, err)

	return cfg
}

func writeAndParseConfigWithError(t *testing.T, content, extension, error string) {
	tmpDir := t.TempDir()
	tmpFile := filepath.Join(tmpDir, "config"+extension)

	err := os.WriteFile(tmpFile, []byte(content), 0666)
	require.NoError(t, err)

	_, err = ParseConfig(tmpFile, nil)
	require.ErrorContains(t, err, error)
}

func TestConfigDefaults(t *testing.T) {
	t.Parallel()

	cfg := writeAndParseConfig(t, "", ".yml")
	require.NoError(t, cfg.Validate())

	require.EqualValues(t, DefaultTLS, cfg.TLS)
	require.EqualValues(t, DefaultAddress, cfg.Address)
	require.EqualValues(t, DefaultPort, cfg.Port)
	require.EqualValues(t, DefaultPrefix, cfg.Prefix)
	require.EqualValues(t, "console", cfg.Log.Format)
	require.EqualValues(t, false, cfg.Log.Colors)
	require.EqualValues(t, []string{"stderr"}, cfg.Log.Outputs)

	dir, err := os.Getwd()
	require.NoError(t, err)
	require.Equal(t, dir, cfg.Directory)

	require.Empty(t, cfg.CORS.AllowedOrigins)
	require.EqualValues(t, []string{"Authorization", "Content-Type", "Content-Range", "Depth", "Destination", "If", "If-Match", "If-None-Match", "Lock-Token", "Overwrite", "Timeout", "Translate", "X-Update-Range"}, cfg.CORS.AllowedHeaders)
	require.EqualValues(t, []string{"ETag"}, cfg.CORS.ExposedHeaders)
	require.EqualValues(t, []string{"COPY", "DELETE", "GET", "HEAD", "LOCK", "MKCOL", "MOVE", "OPTIONS", "PATCH", "POST", "PROPFIND", "PROPPATCH", "PUT", "UNLOCK"}, cfg.CORS.AllowedMethods)
	require.False(t, cfg.Listing.Enabled)
	require.False(t, cfg.Listing.HideParentDir)
	require.True(t, cfg.Listing.ShowPath)
	require.False(t, cfg.CORS.AllowPrivateNetwork)
}

func TestConfigListingHeaderFooterMustBeSetTogether(t *testing.T) {
	t.Parallel()

	writeAndParseConfigWithError(t, `
listing:
  header: "<html><body>"
`, ".yml", "header and footer must both be set")

	writeAndParseConfigWithError(t, `
listing:
  footer: "</body></html>"
`, ".yml", "header and footer must both be set")

	cfg := writeAndParseConfig(t, `
listing:
  header: "<html><body>"
  footer: "</body></html>"
`, ".yml")
	require.NoError(t, cfg.Validate())
}

func TestConfigListingEnvOverrides(t *testing.T) {
	t.Setenv("WD_LISTING_HIDE_PARENT_DIR", "true")
	t.Setenv("WD_LISTING_HEADER", "<html><body>")
	t.Setenv("WD_LISTING_FOOTER", "</body></html>")

	cfg := writeAndParseConfig(t, "", ".yml")
	require.NoError(t, cfg.Validate())

	require.True(t, cfg.Listing.HideParentDir)
	require.Equal(t, "<html><body>", cfg.Listing.Header)
	require.Equal(t, "</body></html>", cfg.Listing.Footer)
}

func TestConfigCascade(t *testing.T) {
	t.Parallel()

	// Directories are resolved to absolute paths, which differ by platform
	// (for example "/" becomes the current drive root on Windows).
	rootDirectory, err := filepath.Abs("/")
	require.NoError(t, err)
	basic := filepath.ToSlash(t.TempDir())
	basicDirectory, err := filepath.Abs(basic)
	require.NoError(t, err)

	check := func(t *testing.T, cfg *Config) {
		require.True(t, cfg.Permissions.Read)
		require.True(t, cfg.Permissions.Create)
		require.False(t, cfg.Permissions.Delete)
		require.False(t, cfg.Permissions.Update)
		require.Equal(t, rootDirectory, cfg.Directory)
		require.Len(t, cfg.Rules, 1)

		require.Len(t, cfg.Users, 2)
		require.True(t, cfg.Users[0].Permissions.Read)
		require.True(t, cfg.Users[0].Permissions.Create)
		require.False(t, cfg.Users[0].Permissions.Delete)
		require.False(t, cfg.Users[0].Permissions.Update)
		require.Equal(t, rootDirectory, cfg.Users[0].Directory)
		require.Len(t, cfg.Users[0].Rules, 1)

		require.True(t, cfg.Users[1].Permissions.Read)
		require.False(t, cfg.Users[1].Permissions.Create)
		require.False(t, cfg.Users[1].Permissions.Delete)
		require.False(t, cfg.Users[1].Permissions.Update)
		require.Equal(t, basicDirectory, cfg.Users[1].Directory)
		require.Len(t, cfg.Users[1].Rules, 0)
	}

	t.Run("YAML", func(t *testing.T) {
		content := `
directory: /
permissions: CR
rules:
  - path: /public/access/
    permissions: R

users:
  - username: admin
    password: '{bcrypt}$2a$04$kzmQjPdPRYQ3i.UuJ1UaReSy8FpNxH3UherO0/1BS34jASDnEuRrq'
  - username: basic
    password: '{bcrypt}$2a$04$np7ILlaXzISo/C0I.XFGr.HhSwn67Fc5KhRpnPv3.CVOVB.HNJY7C'
    directory: %s
    permissions: R
    rules: []
    rules_behavior: overwrite`

		cfg := writeAndParseConfig(t, fmt.Sprintf(content, basic), ".yml")
		require.NoError(t, cfg.Validate())

		check(t, cfg)
	})

	t.Run("JSON", func(t *testing.T) {
		content := `{
	"directory": "/",
	"permissions": "CR",
	"rules": [
		{
			"path": "/public/access/",
			"permissions": "R"
		}
	],
	"users": [
		{
			"username": "admin",
			"password": "{bcrypt}$2a$04$kzmQjPdPRYQ3i.UuJ1UaReSy8FpNxH3UherO0/1BS34jASDnEuRrq"
		},
		{
			"username": "basic",
			"password": "{bcrypt}$2a$04$np7ILlaXzISo/C0I.XFGr.HhSwn67Fc5KhRpnPv3.CVOVB.HNJY7C",
			"directory": "%s",
			"permissions": "R",
			"rules": [],
			"rules_behavior": "overwrite"
		}
	]
}`

		cfg := writeAndParseConfig(t, fmt.Sprintf(content, basic), ".json")
		require.NoError(t, cfg.Validate())

		check(t, cfg)
	})

	t.Run("`TOML", func(t *testing.T) {
		content := `
directory = "/"
permissions = "CR"

[[rules]]
path = "/public/access/"
permissions = "R"

[[users]]
username = "admin"
password = "{bcrypt}$2a$04$kzmQjPdPRYQ3i.UuJ1UaReSy8FpNxH3UherO0/1BS34jASDnEuRrq"

[[users]]
username = "basic"
password = "{bcrypt}$2a$04$np7ILlaXzISo/C0I.XFGr.HhSwn67Fc5KhRpnPv3.CVOVB.HNJY7C"
directory = "%s"
permissions = "R"
rules = []
rules_behavior = "overwrite"
`

		cfg := writeAndParseConfig(t, fmt.Sprintf(content, basic), ".toml")
		require.NoError(t, cfg.Validate())

		check(t, cfg)
	})
}

func TestConfigDirectories(t *testing.T) {
	t.Parallel()

	t.Run("Mixed Entries", func(t *testing.T) {
		t.Parallel()

		dirC := t.TempDir()
		dirD := t.TempDir()
		dirE := t.TempDir()

		cfg := writeAndParseConfig(t, `
directories:
  - `+dirC+`
  - d2: `+dirD+`
  - name: archive
    path: `+dirE+`
`, ".yml")
		require.NoError(t, cfg.Validate())

		require.True(t, cfg.useDirectories)
		require.Equal(t, filepath.Base(dirC), cfg.Directories[0].Name)
		require.Equal(t, dirC, cfg.Directories[0].Path)
		require.Equal(t, "d2", cfg.Directories[1].Name)
		require.Equal(t, dirD, cfg.Directories[1].Path)
		require.Equal(t, "archive", cfg.Directories[2].Name)
		require.Equal(t, dirE, cfg.Directories[2].Path)
	})

	t.Run("JSON", func(t *testing.T) {
		t.Parallel()

		dirC := t.TempDir()
		dirD := t.TempDir()
		dirE := t.TempDir()

		cfg := writeAndParseConfig(t, `{
	"directories": [
		`+strconv.Quote(dirC)+`,
		{ "d2": `+strconv.Quote(dirD)+` },
		{ "name": "archive", "path": `+strconv.Quote(dirE)+` }
	]
}`, ".json")
		require.NoError(t, cfg.Validate())

		require.True(t, cfg.useDirectories)
		require.Equal(t, filepath.Base(dirC), cfg.Directories[0].Name)
		require.Equal(t, dirC, cfg.Directories[0].Path)
		require.Equal(t, "d2", cfg.Directories[1].Name)
		require.Equal(t, dirD, cfg.Directories[1].Path)
		require.Equal(t, "archive", cfg.Directories[2].Name)
		require.Equal(t, dirE, cfg.Directories[2].Path)
	})

	t.Run("TOML", func(t *testing.T) {
		t.Parallel()

		dirD := t.TempDir()
		dirE := t.TempDir()

		cfg := writeAndParseConfig(t, `
[[directories]]
d2 = `+strconv.Quote(dirD)+`

[[directories]]
name = "archive"
path = `+strconv.Quote(dirE)+`
`, ".toml")
		require.NoError(t, cfg.Validate())

		require.True(t, cfg.useDirectories)
		require.Equal(t, "d2", cfg.Directories[0].Name)
		require.Equal(t, dirD, cfg.Directories[0].Path)
		require.Equal(t, "archive", cfg.Directories[1].Name)
		require.Equal(t, dirE, cfg.Directories[1].Path)
	})

	t.Run("Mutually Exclusive Global Directory Fields", func(t *testing.T) {
		t.Parallel()

		writeAndParseConfigWithError(t, `
directory: /tmp
directories:
  - /tmp
`, ".yml", "directory and directories cannot both be defined")
	})

	t.Run("Mutually Exclusive User Directory Fields", func(t *testing.T) {
		t.Parallel()

		writeAndParseConfigWithError(t, `
users:
  - username: basic
    password: '{bcrypt}$2a$04$np7ILlaXzISo/C0I.XFGr.HhSwn67Fc5KhRpnPv3.CVOVB.HNJY7C'
    directory: /tmp
    directories:
      - /tmp
`, ".yml", "cannot define both directory and directories")
	})

	t.Run("Duplicate Mount Names", func(t *testing.T) {
		t.Parallel()

		parent := t.TempDir()
		dir := filepath.Join(parent, "dup")
		require.NoError(t, os.Mkdir(dir, 0775))

		writeAndParseConfigWithError(t, `
directories:
  - `+dir+`
  - dup: /tmp
`, ".yml", "duplicate mount name")
	})

	t.Run("Cascade Mode", func(t *testing.T) {
		t.Parallel()

		global := t.TempDir()
		single := t.TempDir()
		userMulti := t.TempDir()

		cfg := writeAndParseConfig(t, `
directories:
  - global: `+global+`
users:
  - username: inherited
    password: '{bcrypt}$2a$04$Q6R/oWv5a2r12uTYqBsPvuxaxsEub37AA8B7kvHM2kRoDoVJuYySC'
  - username: single
    password: '{bcrypt}$2a$04$Hj0kgqrXugqCMSkfC8/HA.EpNw0ft9QywFT8SvHeOy0jPlZItHFH2'
    directory: `+single+`
  - username: multi
    password: '{bcrypt}$2a$04$D7vBC4YYwcajq85tJeYk7eVeVGZ3CBFUOl9JndBTj7B8DAYuDG/Oy'
    directories:
      - owned: `+userMulti+`
`, ".yml")
		require.NoError(t, cfg.Validate())

		require.True(t, cfg.useDirectories)
		require.True(t, cfg.Users[0].useDirectories)
		require.Equal(t, DirectoryMounts{{Name: "global", Path: global}}, cfg.Users[0].Directories)
		require.False(t, cfg.Users[1].useDirectories)
		require.Equal(t, single, cfg.Users[1].Directory)
		require.True(t, cfg.Users[2].useDirectories)
		require.Equal(t, DirectoryMounts{{Name: "owned", Path: userMulti}}, cfg.Users[2].Directories)
	})
}

func TestConfigDirectoriesEnvOverrides(t *testing.T) {
	global := t.TempDir()
	single := t.TempDir()
	userMulti := t.TempDir()

	t.Setenv("WD_DIRECTORIES", global)
	t.Setenv("WD_USERS_1_DIRECTORY", single)
	t.Setenv("WD_USERS_2_DIRECTORIES", userMulti)

	cfg := writeAndParseConfig(t, `
users:
  - username: inherited
    password: '{bcrypt}$2a$04$Q6R/oWv5a2r12uTYqBsPvuxaxsEub37AA8B7kvHM2kRoDoVJuYySC'
  - username: single
    password: '{bcrypt}$2a$04$Hj0kgqrXugqCMSkfC8/HA.EpNw0ft9QywFT8SvHeOy0jPlZItHFH2'
  - username: multi
    password: '{bcrypt}$2a$04$D7vBC4YYwcajq85tJeYk7eVeVGZ3CBFUOl9JndBTj7B8DAYuDG/Oy'
`, ".yml")
	require.NoError(t, cfg.Validate())

	require.True(t, cfg.useDirectories)
	require.Equal(t, DirectoryMounts{{Name: filepath.Base(global), Path: global}}, cfg.Directories)
	require.True(t, cfg.Users[0].useDirectories)
	require.Equal(t, DirectoryMounts{{Name: filepath.Base(global), Path: global}}, cfg.Users[0].Directories)
	require.False(t, cfg.Users[1].useDirectories)
	require.Equal(t, single, cfg.Users[1].Directory)
	require.True(t, cfg.Users[2].useDirectories)
	require.Equal(t, DirectoryMounts{{Name: filepath.Base(userMulti), Path: userMulti}}, cfg.Users[2].Directories)
}

func TestConfigUserEnvOverrides(t *testing.T) {
	t.Setenv("WD_USERS_0_PERMISSIONS", "R")
	t.Setenv("WD_USERS_1_PERMISSIONS", "none")
	t.Setenv("WD_USERS_1_RULES_BEHAVIOR", "overwrite")

	cfg := writeAndParseConfig(t, `
directory: /
permissions: CRUD
rules_behavior: append
rules:
  - path: /secret
    permissions: none
users:
  - username: inherited
    password: '{bcrypt}$2a$04$Q6R/oWv5a2r12uTYqBsPvuxaxsEub37AA8B7kvHM2kRoDoVJuYySC'
  - username: own
    password: '{bcrypt}$2a$04$U5id0lvdVU5HFk.AThfgTuDJROa7n1LrQCowYfL5Cvf5Hv2xNapU6'
    permissions: CRUD
    rules:
      - path: /mine`, ".yml")
	require.NoError(t, cfg.Validate())

	require.Equal(t, Permissions{Read: true}, cfg.Users[0].Permissions)
	require.Equal(t, RulesAppend, cfg.Users[0].RulesBehavior)
	require.Len(t, cfg.Users[0].Rules, 1)
	require.Equal(t, "/secret", cfg.Users[0].Rules[0].Path)

	require.Equal(t, Permissions{}, cfg.Users[1].Permissions)
	require.Equal(t, RulesOverwrite, cfg.Users[1].RulesBehavior)
	require.Len(t, cfg.Users[1].Rules, 1)
	require.Equal(t, "/mine", cfg.Users[1].Rules[0].Path)
}

func TestConfigUserRulesEnvRejected(t *testing.T) {
	t.Setenv("WD_USERS_0_RULES", "placeholder")

	writeAndParseConfigWithError(t, `
directory: /
rules:
  - path: /secret
    permissions: none
users:
  - username: foo
    password: '{bcrypt}$2a$04$N8tMl4zK7736ZOovwLwN6O/Qgxz9B1b.Oo9GKE9sl/Hg8b3CowuGe'`, ".yml", "rules cannot be set via environment variables")
}

func TestConfigUserEnvUnapplied(t *testing.T) {
	config := "directory: /\nusers:\n  - username: alice\n    password: '{bcrypt}$2a$04$jiT7Z2btlIG5sbs4aLoF4u5Z.I/K/TNAY0iSaDQTQd1jLz9TxYe2S'\n"

	for _, name := range []string{"WD_USERS_0_PASSWORD", "WD_USERS_0_USERNAME", "WD_USERS_1_DIRECTORY", "WD_USERS_X_PERMISSIONS"} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(name, "new")
			writeAndParseConfigWithError(t, config, ".yml", name)
		})
	}
}

func TestConfigUserEnvPermissionsNone(t *testing.T) {
	t.Setenv("WD_USERS_0_PERMISSIONS", "none")

	cfg := writeAndParseConfig(t, `
directory: /
permissions: CRUD
rules:
  - path: /secret
    permissions: none
users:
  - username: foo
    password: '{bcrypt}$2a$04$N8tMl4zK7736ZOovwLwN6O/Qgxz9B1b.Oo9GKE9sl/Hg8b3CowuGe'`, ".yml")
	require.NoError(t, cfg.Validate())

	require.Equal(t, Permissions{}, cfg.Users[0].Permissions)
	require.Len(t, cfg.Users[0].Rules, 1)
	require.Equal(t, "/secret", cfg.Users[0].Rules[0].Path)
}

func TestConfigUserEnvEmptyInherits(t *testing.T) {
	t.Setenv("WD_USERS_0_PERMISSIONS", "")
	t.Setenv("WD_USERS_0_RULES_BEHAVIOR", "")
	t.Setenv("WD_USERS_0_RULES", "")

	cfg := writeAndParseConfig(t, `
directory: /
permissions: CRUD
rules_behavior: append
rules:
  - path: /secret
    permissions: none
users:
  - username: foo
    password: '{bcrypt}$2a$04$N8tMl4zK7736ZOovwLwN6O/Qgxz9B1b.Oo9GKE9sl/Hg8b3CowuGe'`, ".yml")
	require.NoError(t, cfg.Validate())

	require.Equal(t, cfg.Permissions, cfg.Users[0].Permissions)
	require.Equal(t, RulesAppend, cfg.Users[0].RulesBehavior)
	require.Len(t, cfg.Users[0].Rules, 1)
	require.Equal(t, "/secret", cfg.Users[0].Rules[0].Path)
}

func TestConfigUserFileOverrides(t *testing.T) {
	t.Parallel()

	cfg := writeAndParseConfig(t, `
directory: /
permissions: CRUD
rules_behavior: append
rules:
  - path: /secret
    permissions: none
users:
  - username: none
    password: '{bcrypt}$2a$04$z9ZPUQPyP.0C0GbAXyzIYeucGYChlSeq4Evtxve9H5/m.RykAME/q'
    permissions: none
  - username: overwrite
    password: '{bcrypt}$2a$04$hpliRJgnw1JuAvprolkTjuKwMlDJ5gWGkL.bujCiozlP.b8oSAEp2'
    rules_behavior: overwrite
    rules:
      - path: /mine
  - username: empty
    password: '{bcrypt}$2a$04$XxGF0mfS7Ry4NDjNp3b.DucGs.EEYkae2DZUiZJ6Lvnha0lUC.tue'
    rules:`, ".yml")
	require.NoError(t, cfg.Validate())

	require.Equal(t, Permissions{}, cfg.Users[0].Permissions)
	require.Len(t, cfg.Users[0].Rules, 1)

	require.Equal(t, RulesOverwrite, cfg.Users[1].RulesBehavior)
	require.Len(t, cfg.Users[1].Rules, 1)
	require.Equal(t, "/mine", cfg.Users[1].Rules[0].Path)

	require.Equal(t, cfg.Permissions, cfg.Users[2].Permissions)
	require.Len(t, cfg.Users[2].Rules, 1)
	require.Equal(t, "/secret", cfg.Users[2].Rules[0].Path)
}

func TestConfigKeys(t *testing.T) {
	t.Parallel()

	cfg := writeAndParseConfig(t, `
cors:
  enabled: true
  credentials: true
  allow_private_network: true
  allowed_headers:
    - Depth
  allowed_origins:
    - http://localhost:8080
  allowed_methods:
    - GET
  exposed_headers:
    - Content-Length
    - Content-Range`, ".yml")
	require.NoError(t, cfg.Validate())

	require.True(t, cfg.CORS.Enabled)
	require.True(t, cfg.CORS.Credentials)
	require.True(t, cfg.CORS.AllowPrivateNetwork)
	require.EqualValues(t, []string{"Content-Length", "Content-Range"}, cfg.CORS.ExposedHeaders)
	require.EqualValues(t, []string{"Depth"}, cfg.CORS.AllowedHeaders)
	require.EqualValues(t, []string{"http://localhost:8080"}, cfg.CORS.AllowedOrigins)
	require.EqualValues(t, []string{"GET"}, cfg.CORS.AllowedMethods)
}

func TestConfigRules(t *testing.T) {
	t.Run("Only Regex or Path", func(t *testing.T) {
		content := `
directory: /
rules:
  - regex: '^.+\.js$'
    path: /public/access/`

		writeAndParseConfigWithError(t, content, ".yaml", "cannot define both regex and path")
	})

	t.Run("Regex or Path Required", func(t *testing.T) {
		content := `
directory: /
rules:
  - permissions: CRUD`

		writeAndParseConfigWithError(t, content, ".yaml", "must either define a path of a regex")
	})

	t.Run("Parse", func(t *testing.T) {
		content := `
directory: /
rules:
  - regex: '^.+\.js$'
  - path: /public/access/`

		cfg := writeAndParseConfig(t, content, ".yaml")
		require.NoError(t, cfg.Validate())

		require.Len(t, cfg.Rules, 2)

		require.Empty(t, cfg.Rules[0].Path)
		require.NotNil(t, cfg.Rules[0].Regex)
		require.True(t, cfg.Rules[0].Regex.MatchString("/my/path/to/file.js"))
		require.False(t, cfg.Rules[0].Regex.MatchString("/my/path/to/file.ts"))

		require.NotEmpty(t, cfg.Rules[1].Path)
		require.Nil(t, cfg.Rules[1].Regex)
	})

	t.Run("Unclean Path", func(t *testing.T) {
		for _, p := range []string{"secret/", "./secret/", "/secret//", "/public/../secret/"} {
			content := `
directory: /
rules:
  - path: ` + p

			cfg := writeAndParseConfig(t, content, ".yaml")
			require.NoError(t, cfg.Validate())
			require.Equal(t, "/secret/", cfg.Rules[0].Path, p)
		}
	})

	t.Run("Rules Behavior (Overwrite)", func(t *testing.T) {
		content := `
directory: /
rules:
  - regex: '^.+\.js$'
  - path: /public/access/
rules_behavior: overwrite

users:
  - username: foo
    password: '{bcrypt}$2a$04$N8tMl4zK7736ZOovwLwN6O/Qgxz9B1b.Oo9GKE9sl/Hg8b3CowuGe'
    rules:
    - path: /private/access/`

		cfg := writeAndParseConfig(t, content, ".yaml")
		require.NoError(t, cfg.Validate())

		require.Len(t, cfg.Rules, 2)

		require.Empty(t, cfg.Rules[0].Path)
		require.NotNil(t, cfg.Rules[0].Regex)
		require.True(t, cfg.Rules[0].Regex.MatchString("/my/path/to/file.js"))
		require.False(t, cfg.Rules[0].Regex.MatchString("/my/path/to/file.ts"))

		require.EqualValues(t, "/public/access/", cfg.Rules[1].Path)
		require.Nil(t, cfg.Rules[1].Regex)

		require.Len(t, cfg.Users, 1)
		require.Len(t, cfg.Users[0].Rules, 1)
		require.EqualValues(t, "/private/access/", cfg.Users[0].Rules[0].Path)
	})

	t.Run("Rules Behavior (Default: Append)", func(t *testing.T) {
		content := `
directory: /
rules:
  - regex: '^.+\.js$'
  - path: /public/access/

users:
  - username: foo
    password: '{bcrypt}$2a$04$N8tMl4zK7736ZOovwLwN6O/Qgxz9B1b.Oo9GKE9sl/Hg8b3CowuGe'
    rules:
    - path: /private/access/`

		cfg := writeAndParseConfig(t, content, ".yaml")
		require.NoError(t, cfg.Validate())

		require.Len(t, cfg.Rules, 2)

		require.Empty(t, cfg.Rules[0].Path)
		require.NotNil(t, cfg.Rules[0].Regex)
		require.True(t, cfg.Rules[0].Regex.MatchString("/my/path/to/file.js"))
		require.False(t, cfg.Rules[0].Regex.MatchString("/my/path/to/file.ts"))

		require.EqualValues(t, "/public/access/", cfg.Rules[1].Path)
		require.Nil(t, cfg.Rules[1].Regex)

		require.Len(t, cfg.Users, 1)
		require.Len(t, cfg.Users[0].Rules, 3)

		require.EqualValues(t, cfg.Rules[0], cfg.Users[0].Rules[0])
		require.EqualValues(t, cfg.Rules[1], cfg.Users[0].Rules[1])
		require.EqualValues(t, "/private/access/", cfg.Users[0].Rules[2].Path)
	})
}

func TestConfigEnv(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("WD_PORT", "1234")
	t.Setenv("WD_DEBUG", "true")
	t.Setenv("WD_PERMISSIONS", "CRUD")
	t.Setenv("WD_DIRECTORY", dir)

	cfg, err := ParseConfig("", nil)
	require.NoError(t, err)

	assert.Equal(t, 1234, cfg.Port)
	assert.Equal(t, dir, cfg.Directory)
	assert.Equal(t, true, cfg.Debug)
	require.True(t, cfg.Permissions.Read)
	require.True(t, cfg.Permissions.Create)
	require.True(t, cfg.Permissions.Delete)
	require.True(t, cfg.Permissions.Update)
}

func TestConfigPrefixNormalized(t *testing.T) {
	t.Parallel()

	for prefix, want := range map[string]string{"dav": "/dav", "/dav/": "/dav", "/dav": "/dav", "/cafe\u0301/": "/café", "/": "/", `""`: "/"} {
		cfg := writeAndParseConfig(t, "directory: /\nprefix: "+prefix, ".yml")
		require.Equal(t, want, cfg.Prefix, prefix)
	}
}

func TestConfigDirectoryMustExist(t *testing.T) {
	t.Parallel()

	dir := filepath.ToSlash(t.TempDir())
	missing, file := dir+"/missing", dir+"/file"
	require.NoError(t, os.WriteFile(file, nil, 0666))

	parse := func(content string) error {
		config := filepath.Join(t.TempDir(), "config.yml")
		require.NoError(t, os.WriteFile(config, []byte(content), 0666))
		_, err := ParseConfig(config, nil)
		return err
	}

	require.ErrorIs(t, parse("directory: "+missing), os.ErrNotExist)
	require.ErrorContains(t, parse("directory: "+file), "is not a directory")
	require.ErrorIs(t, parse("directory: "+dir+"\nusers:\n  - username: a\n    password: '{bcrypt}$2a$04$.YVze4CyAyXukwJekpsmVeMxBrxIWhm05FL0ID0Y1C9M37HjqtUrm'\n    directory: "+missing), os.ErrNotExist)

	// Mounts may be missing, such as a disk not plugged in.
	require.NoError(t, parse("directories:\n  - "+missing))
}

func TestConfigCORSRequiresOrigins(t *testing.T) {
	t.Parallel()

	writeAndParseConfigWithError(t, "directory: /\ncors:\n  enabled: true", ".yml", "cors.allowed_origins must be set")
	writeAndParseConfig(t, "directory: /\ncors:\n  enabled: true\n  allowed_origins: ['*']", ".yml")
}

func TestConfigTLSRequiresPaths(t *testing.T) {
	t.Parallel()

	writeAndParseConfigWithError(t, "directory: /\ntls: true", ".yml", "Cert must be defined")
	writeAndParseConfigWithError(t, "directory: /\ntls: true\ncert: /cert.pem", ".yml", "Key must be defined")
}

func TestConfigInvalidHSTS(t *testing.T) {
	t.Parallel()

	for _, value := range []string{"31536000", "yes"} {
		writeAndParseConfigWithError(t, "directory: /\nhsts: "+value, ".yml", "hsts must be")
	}
}

func TestConfigUnknownKeys(t *testing.T) {
	t.Parallel()

	writeAndParseConfigWithError(t, "user:\n  - username: admin\n    password: '{bcrypt}$2a$04$kzmQjPdPRYQ3i.UuJ1UaReSy8FpNxH3UherO0/1BS34jASDnEuRrq'\n", ".yml", "invalid keys: user")
	writeAndParseConfigWithError(t, "cors:\n  allowedHosts: ['*']\n", ".yml", "invalid keys: allowedhosts")

	flags := pflag.NewFlagSet("webdav", pflag.ContinueOnError)
	flags.String("config", "", "")
	flags.Bool("help", false, "")
	flags.Int("port", DefaultPort, "")
	require.NoError(t, flags.Parse([]string{"--port", "8080"}))

	tmpFile := filepath.Join(t.TempDir(), "config.yml")
	require.NoError(t, os.WriteFile(tmpFile, nil, 0666))

	cfg, err := ParseConfig(tmpFile, flags)
	require.NoError(t, err)
	require.Equal(t, 8080, cfg.Port)
}

func TestConfigMalformedBcryptHash(t *testing.T) {
	t.Parallel()

	writeAndParseConfigWithError(t, `
directory: /
users:
  - username: basic
    password: "{bcrypt}$2y$10$abc"
`, ".yml", `invalid user "basic"`)
}

func TestConfigPlaintextPassword(t *testing.T) {
	t.Parallel()

	writeAndParseConfigWithError(t, `
directory: /
users:
  - username: basic
    password: basic
`, ".yml", "password must be a {bcrypt} hash")
}

func TestConfigParseUserPasswordEnvironment(t *testing.T) {
	content := `
directory: /
users:
  - username: '{env}USER1_USERNAME'
    password: '{env}USER1_PASSWORD'
  - username: basic
    password: '{bcrypt}$2a$04$np7ILlaXzISo/C0I.XFGr.HhSwn67Fc5KhRpnPv3.CVOVB.HNJY7C'
`

	writeAndParseConfigWithError(t, content, ".yml", `invalid user "{env}USER1_USERNAME": username environment variable is empty`)

	err := os.Setenv("USER1_USERNAME", "admin")
	require.NoError(t, err)

	writeAndParseConfigWithError(t, content, ".yml", "password environment variable is empty")

	err = os.Setenv("USER1_PASSWORD", "{bcrypt}$2a$04$kzmQjPdPRYQ3i.UuJ1UaReSy8FpNxH3UherO0/1BS34jASDnEuRrq")
	require.NoError(t, err)

	cfg := writeAndParseConfig(t, content, ".yaml")
	require.NoError(t, cfg.Validate())

	require.Equal(t, "admin", cfg.Users[0].Username)
	require.Equal(t, "basic", cfg.Users[1].Username)

	require.True(t, cfg.Users[0].checkPassword("admin"))
	require.True(t, cfg.Users[1].checkPassword("basic"))
}

func TestConfigDuplicateUsernames(t *testing.T) {
	t.Run("Literal", func(t *testing.T) {
		t.Parallel()

		writeAndParseConfigWithError(t, `
users:
  - username: alice
    password: '{bcrypt}$2a$04$d/5FRlqlwoc7oEZmBlBQbe0VhNI.BLxnLavze2SF7n6N8Y.cbbrUa'
  - username: alice
    password: '{bcrypt}$2a$04$yEeS31ydoNqr2dB6Cid6Uut1wi2xII86Gx6xDlBVe2A/uh5g2hVOu'
`, ".yml", `duplicate username "alice"`)
	})

	t.Run("Environment", func(t *testing.T) {
		t.Setenv("COLLIDE_USERNAME", "alice")

		writeAndParseConfigWithError(t, `
users:
  - username: alice
    password: '{bcrypt}$2a$04$d/5FRlqlwoc7oEZmBlBQbe0VhNI.BLxnLavze2SF7n6N8Y.cbbrUa'
  - username: '{env}COLLIDE_USERNAME'
    password: '{bcrypt}$2a$04$yEeS31ydoNqr2dB6Cid6Uut1wi2xII86Gx6xDlBVe2A/uh5g2hVOu'
`, ".yml", `duplicate username "alice"`)
	})

	t.Run("Case Sensitive", func(t *testing.T) {
		t.Parallel()

		cfg := writeAndParseConfig(t, `
users:
  - username: alice
    password: '{bcrypt}$2a$04$d/5FRlqlwoc7oEZmBlBQbe0VhNI.BLxnLavze2SF7n6N8Y.cbbrUa'
  - username: Alice
    password: '{bcrypt}$2a$04$yEeS31ydoNqr2dB6Cid6Uut1wi2xII86Gx6xDlBVe2A/uh5g2hVOu'
`, ".yml")
		require.Len(t, cfg.Users, 2)
	})
}

func TestConfigWorkingDirectorySearchedLast(t *testing.T) {
	exe, err := os.Executable()
	require.NoError(t, err)

	beside := filepath.Join(filepath.Dir(exe), "config.yml")
	file, err := os.OpenFile(beside, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0666)
	if err != nil {
		t.Skip("cannot create a config next to the test binary")
	}
	t.Cleanup(func() { _ = os.Remove(beside) })
	_, err = file.WriteString("port: 1111")
	require.NoError(t, errors.Join(err, file.Close()))

	t.Chdir(t.TempDir())
	require.NoError(t, os.WriteFile("config.yml", []byte("port: 2222"), 0666))

	cfg, err := ParseConfig("", nil)
	require.NoError(t, err)
	require.Equal(t, 1111, cfg.Port)
}
