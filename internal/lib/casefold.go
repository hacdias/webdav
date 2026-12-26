package lib

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"unicode"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

// defaultCaseInsensitiveFS is true on platforms that are case-insensitive by
// default, and false on platforms that are case-sensitive by default. It is used
// as a fallback when probing the file system fails.
const defaultCaseInsensitiveFS = runtime.GOOS == "darwin" || runtime.GOOS == "windows"

// caseFold applies full Unicode case folding, as APFS does: ſ is s and ß is ss.
var caseFold = cases.Fold()

// foldPath is used to compare paths in a case-insensitive manner, case folding
// them and normalizing to NFC.
func foldPath(p string) string {
	return norm.NFC.String(caseFold.String(norm.NFD.String(p)))
}

// caseInsensitiveFS probes the file system backing dir to see if it is case
// insensitive. It falls back to the platform default when the probe fails.
func caseInsensitiveFS(dir string) bool {
	// A mount missing at startup may turn out to be either, so fold to keep deny rules effective.
	if _, err := os.Stat(dir); os.IsNotExist(err) {
		return true
	}

	// The parent resolves the name of dir, which is another file system when dir
	// is a mount point or a link, so a name inside it is probed first.
	if insensitive, ok := probeInside(dir); ok {
		return insensitive
	}

	if insensitive, ok := sameFlipped(dir); ok {
		return insensitive
	}

	return defaultCaseInsensitiveFS
}

// probeInside probes a name in dir, creating one when it holds none to flip.
func probeInside(dir string) (insensitive, ok bool) {
	if f, err := os.Open(dir); err == nil {
		defer func() { _ = f.Close() }()

		for {
			names, err := f.Readdirnames(64)
			for _, name := range names {
				if insensitive, ok := sameFlipped(filepath.Join(dir, name)); ok {
					return insensitive, true
				}
			}

			if err != nil {
				break
			}
		}
	}

	f, err := os.CreateTemp(dir, "webdav-case-probe-")
	if err != nil {
		return false, false
	}
	_ = f.Close()
	defer func() { _ = os.Remove(f.Name()) }()

	return sameFlipped(f.Name())
}

// sameFlipped reports whether name and its flipped case are the same file, with
// ok false when that cannot be told.
func sameFlipped(name string) (same, ok bool) {
	flipped, ok := flipCase(name)
	if !ok {
		return false, false
	}

	info, err := os.Lstat(name)
	if err != nil {
		return false, false
	}

	other, err := os.Lstat(flipped)
	if err != nil {
		return false, os.IsNotExist(err)
	}

	return os.SameFile(info, other), true
}

// flipCase swaps the case of the first letter in the last element of dir whose
// case mapping round-trips, reporting false when it holds none.
func flipCase(dir string) (string, bool) {
	flipped := false

	base := strings.Map(func(r rune) rune {
		if flipped {
			return r
		}

		switch {
		case unicode.IsLower(r):
			if u := unicode.ToUpper(r); unicode.ToLower(u) == r {
				flipped = true
				return u
			}
		case unicode.IsUpper(r):
			if l := unicode.ToLower(r); unicode.ToUpper(l) == r {
				flipped = true
				return l
			}
		}

		return r
	}, filepath.Base(dir))

	if !flipped {
		return "", false
	}

	return filepath.Join(filepath.Dir(dir), base), true
}
