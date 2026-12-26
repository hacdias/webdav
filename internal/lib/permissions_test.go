package lib

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRuleMatchesFolding(t *testing.T) {
	t.Parallel()

	rule := &Rule{Path: "/pub/"}
	require.NoError(t, rule.Validate())

	// Exact comparison: on a case-sensitive file system "/PUB/" is a different
	// directory, which a rule granting "/pub/" must not reach.
	require.True(t, rule.Matches("/pub/x.txt", false))
	require.False(t, rule.Matches("/PUB/x.txt", false))
	require.False(t, rule.Matches("/Pub/x.txt", false))

	// Folded they name one directory, so the rule governs both.
	require.True(t, rule.Matches("/pub/x.txt", true))
	require.True(t, rule.Matches("/PUB/x.txt", true))
	require.True(t, rule.Matches("/Pub/x.txt", true))

	// A sibling merely starting with the same characters stays unaffected.
	require.False(t, rule.Matches("/public/x.txt", true))

	// APFS folds these as one name, which lower casing misses.
	for rule, path := range map[string]string{
		"/secret/": "/ſecret/x.txt",
		"/Σ/":      "/ς/x.txt",
		"/ss/":     "/ß/x.txt",
		"/fi/":     "/ﬁ/x.txt",
	} {
		r := &Rule{Path: rule}
		require.NoError(t, r.Validate())
		require.True(t, r.Matches(path, true), path)
		require.False(t, r.Matches(path, false), path)
	}

	// APFS keeps İ apart from I, though it lower cases to i.
	dotted := &Rule{Path: "/i/"}
	require.NoError(t, dotted.Validate())
	require.False(t, dotted.Matches("/İ/x.txt", true))
}

func TestRuleMatchesWholeSegments(t *testing.T) {
	t.Parallel()

	rule := &Rule{Path: "/alice"}
	require.NoError(t, rule.Validate())
	for _, caseInsensitive := range []bool{false, true} {
		require.True(t, rule.Matches("/alice", caseInsensitive))
		require.True(t, rule.Matches("/alice/", caseInsensitive))
		require.True(t, rule.Matches("/alice/x.txt", caseInsensitive))
		require.False(t, rule.Matches("/alice-private/x.txt", caseInsensitive))
		require.False(t, rule.Matches("/alice.bak", caseInsensitive))
	}

	require.True(t, rule.Matches("/ALICE/x.txt", true))
	require.False(t, rule.Matches("/ALICE-private/x.txt", true))
	require.True(t, (&Rule{Path: "/"}).Matches("/alice", false))
}

func TestRuleMatchesNormalization(t *testing.T) {
	t.Parallel()

	const (
		nfc = "/café/"  // café, composed
		nfd = "/café/" // café, decomposed
	)

	rule := &Rule{Path: nfc}
	require.NoError(t, rule.Validate())

	// A file system ignoring case treats these spellings as one file too, so
	// folding has to normalize or the rule is evaded by retyping it.
	require.True(t, rule.Matches(nfd+"flag.txt", true))
	require.False(t, rule.Matches(nfd+"flag.txt", false))
}

func TestRuleMatchesCollectionFolding(t *testing.T) {
	t.Parallel()

	rule := &Rule{Path: "/c/"}
	require.NoError(t, rule.Validate())

	require.True(t, rule.matchesCollection("/c", false))
	require.False(t, rule.matchesCollection("/C", false))
	require.True(t, rule.matchesCollection("/C", true))

	// A rule without a trailing slash names a resource, not a collection.
	require.False(t, (&Rule{Path: "/c"}).matchesCollection("/c", false))
}

func TestParentCollection(t *testing.T) {
	t.Parallel()

	require.Equal(t, "/data/", parentCollection("/data/sub"))
	require.Equal(t, "/data/", parentCollection("/data/sub/"))
	require.Equal(t, "/data/sub/", parentCollection("/data/sub/leaf.txt"))
	require.Equal(t, "/", parentCollection("/pub"))
	require.Equal(t, "/", parentCollection("/"))
}

func TestFlipCase(t *testing.T) {
	t.Parallel()

	// flipCase builds a path to stat, so it is separated the way the running
	// system separates paths, not the way request paths are.
	srv := func(name string) string {
		return filepath.Join("/srv", name)
	}

	alt, ok := flipCase(srv("dav"))
	require.True(t, ok)
	require.Equal(t, srv("Dav"), alt)

	alt, ok = flipCase(srv("DAV"))
	require.True(t, ok)
	require.Equal(t, srv("dAV"), alt)

	// Only the first letter flips, so a name whose case mapping does not
	// round-trip is left alone rather than changed by more than its case.
	alt, ok = flipCase(srv("ıstanbul"))
	require.True(t, ok)
	require.Equal(t, srv("ıStanbul"), alt)

	// Nothing to flip.
	_, ok = flipCase(srv("001"))
	require.False(t, ok)
}

func TestCaseInsensitiveFSMissingDirectory(t *testing.T) {
	t.Parallel()

	require.True(t, caseInsensitiveFS(filepath.Join(t.TempDir(), "missing")))
}

// TestCaseInsensitiveFSIgnoresParent covers a directory whose own name the
// parent resolves in either case, here through a link, while it does not.
func TestCaseInsensitiveFSIgnoresParent(t *testing.T) {
	t.Parallel()

	parent := t.TempDir()
	dir := filepath.Join(parent, "data")
	require.NoError(t, os.Mkdir(dir, 0775))

	if err := os.Symlink("data", filepath.Join(parent, "Data")); err != nil {
		t.Skip("needs a case-sensitive file system with links")
	}

	// Empty, so the probe creates a name, which it must not leave behind.
	require.False(t, caseInsensitiveFS(dir))

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, entries)

	require.NoError(t, os.WriteFile(filepath.Join(dir, "file.txt"), nil, 0664))
	require.False(t, caseInsensitiveFS(dir))
}

// TestCaseInsensitiveFSProbesInsideDirectory covers a directory resolving names
// unlike its parent, as a case-insensitive mount on a case-sensitive host does.
func TestCaseInsensitiveFSProbesInsideDirectory(t *testing.T) {
	t.Parallel()

	if runtime.GOOS != "windows" {
		t.Skip("only Windows sets case sensitivity per directory")
	}

	setCaseSensitive := func(dir, state string) {
		t.Helper()
		if out, err := exec.Command("fsutil", "file", "setCaseSensitiveInfo", dir, state).CombinedOutput(); err != nil {
			t.Skipf("per-directory case sensitivity is unavailable: %s", out)
		}
	}

	// The flag only changes on an empty directory, and new ones inherit it.
	parent := filepath.Join(t.TempDir(), "parent")
	require.NoError(t, os.Mkdir(parent, 0775))
	setCaseSensitive(parent, "enable")

	dir := filepath.Join(parent, "data")
	require.NoError(t, os.Mkdir(dir, 0775))
	setCaseSensitive(dir, "disable")

	require.True(t, caseInsensitiveFS(dir))

	require.NoError(t, os.WriteFile(filepath.Join(dir, "secret.txt"), nil, 0664))
	require.True(t, caseInsensitiveFS(dir))
}

func TestRuleMatchesRegexFolding(t *testing.T) {
	t.Parallel()

	rule := &Rule{Regex: regexp.MustCompile("^/secret/")}
	require.NoError(t, rule.Validate())

	require.True(t, rule.Matches("/secret/flag.txt", false))
	require.False(t, rule.Matches("/SECRET/flag.txt", false))

	// Where the file system serves both spellings as one file, the rule has to
	// cover both or it denies nothing.
	require.True(t, rule.Matches("/SECRET/flag.txt", true))

	// A pattern written with upper case has to match the other spellings too.
	upper := &Rule{Regex: regexp.MustCompile("^/Secret/")}
	require.NoError(t, upper.Validate())
	require.False(t, upper.Matches("/secret/flag.txt", false))
	for _, path := range []string{"/Secret/flag.txt", "/secret/flag.txt", "/SECRET/flag.txt"} {
		require.True(t, upper.Matches(path, true), path)
	}
	require.False(t, upper.Matches("/public/flag.txt", true))

	// Folding turns ß into ss, which a pattern written with ß only meets in NFC.
	sharp := &Rule{Regex: regexp.MustCompile("^/Größe/")}
	require.NoError(t, sharp.Validate())
	require.True(t, sharp.Matches("/Gro\u0308ße/flag.txt", true))
}

func TestRuleMatchesRegexCleanPath(t *testing.T) {
	t.Parallel()

	// A collection is matched the same with or without the trailing slash, as listings name it.
	rule := &Rule{Regex: regexp.MustCompile("^/secret/")}
	require.False(t, rule.Matches("/secret", false))
	require.False(t, rule.Matches("/secret/", false))
	require.True(t, rule.Matches("/secret/flag.txt", false))

	both := &Rule{Regex: regexp.MustCompile("^/secret(/|$)")}
	require.True(t, both.Matches("/secret", false))
	require.True(t, both.Matches("/secret/", false))
}
