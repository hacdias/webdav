package lib

import (
	"context"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/net/webdav"
)

// makeListingFS builds an in-memory file system from a map of names to
// contents, where a name ending in "/" is a directory. The in-memory file
// system accepts names that some platforms reject (e.g. ":" or "<" on
// Windows), so hostile names can be tested everywhere.
func makeListingFS(t *testing.T, m map[string]string) webdav.FileSystem {
	ctx := context.Background()
	fs := webdav.NewMemFS()

	for name, data := range m {
		if strings.HasSuffix(name, "/") {
			require.NoError(t, fs.Mkdir(ctx, "/"+strings.TrimSuffix(name, "/"), 0o755))
			continue
		}

		f, err := fs.OpenFile(ctx, "/"+name, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o644)
		require.NoError(t, err)
		_, err = f.Write([]byte(data))
		require.NoError(t, err)
		require.NoError(t, f.Close())
	}

	return fs
}

func renderListing(t *testing.T, fs webdav.FileSystem, dirPath string, sorting ListingSortOptions, listing Listing) string {
	html, err := RenderListing(context.Background(), fs, dirPath, sorting, listing)
	require.NoError(t, err)
	return html
}

var sortByNameAsc = ListingSortOptions{Field: listingSortByName, Order: listingSortAsc}

func TestParseListingSortQuery(t *testing.T) {
	t.Run("defaults", func(t *testing.T) {
		got := ParseListingSortQuery(url.Values{})
		require.Equal(t, ListingSortOptions{Field: listingSortByDate, Order: listingSortDesc}, got)
	})

	t.Run("valid values", func(t *testing.T) {
		got := ParseListingSortQuery(url.Values{"C": {"S"}, "O": {"D"}})
		require.Equal(t, ListingSortOptions{Field: listingSortBySize, Order: listingSortDesc}, got)
	})

	t.Run("invalid values fallback", func(t *testing.T) {
		got := ParseListingSortQuery(url.Values{"C": {"invalid"}, "O": {"nope"}})
		require.Equal(t, ListingSortOptions{Field: listingSortByDate, Order: listingSortDesc}, got)
	})
}

func TestRenderDirectoryListingBasic(t *testing.T) {
	fs := makeListingFS(t, map[string]string{
		"file.txt": "content",
		"subdir/":  "",
	})

	html := renderListing(t, fs, "/", sortByNameAsc, Listing{ShowPath: true})

	require.Contains(t, html, "<!DOCTYPE html>")
	require.Contains(t, html, `<table id="list">`)
	require.Contains(t, html, "<title>Index of /</title>")
	require.Contains(t, html, "<h1>Index of /</h1>")
	require.Contains(t, html, `<th colspan="2"><a href="?C=N&amp;O=D">File Name ↑</a></th>`)
	require.Contains(t, html, `<th class="size"><a href="?C=S&amp;O=A">File Size</a></th>`)
	require.Contains(t, html, `<th class="date"><a href="?C=M&amp;O=A">Date</a></th>`)
	require.Contains(t, html, `<a href="subdir/" title="subdir">subdir/</a>`)
	require.Contains(t, html, `<td colspan="2" class="link"><a href="file.txt" title="file.txt">file.txt</a></td>`)
	require.Contains(t, html, `<td class="size">7 B</td>`)
	require.Contains(t, html, `<td class="date">`)
	require.NotContains(t, html, `td class="name"`)
	require.NotContains(t, html, `a class="link"`)
	require.True(t, strings.HasSuffix(html, "</tbody>\n</table></body>\n</html>"))
}

func TestRenderDirectoryListingHeaderFooter(t *testing.T) {
	fs := makeListingFS(t, nil)
	html := renderListing(t, fs, "/", sortByNameAsc, Listing{
		Header:   "<!DOCTYPE html><html><head><title>Custom</title></head><body><h1>HEADER</h1>",
		Footer:   "<p>FOOTER</p></body></html>",
		ShowPath: true,
	})

	require.True(t, strings.HasPrefix(html, "<!DOCTYPE html><html><head><title>Custom</title></head><body><h1>HEADER</h1>"))
	require.True(t, strings.HasSuffix(html, "</table><p>FOOTER</p></body></html>"))
	require.Equal(t, 1, strings.Count(html, "<html>"))
	require.Equal(t, 1, strings.Count(html, "</html>"))
	require.Equal(t, 1, strings.Count(html, "<body>"))
	require.Equal(t, 1, strings.Count(html, "</body>"))
	require.NotContains(t, html, `<html lang="en">`)
}

func TestRenderDirectoryListingEscapingAndLinks(t *testing.T) {
	fs := makeListingFS(t, map[string]string{
		"a b&c<d>.txt": "x",
		"mydir/":       "",
	})

	html := renderListing(t, fs, "/", sortByNameAsc, Listing{ShowPath: true})

	require.Contains(t, html, `title="a b&amp;c&lt;d&gt;.txt">a b&amp;c&lt;d&gt;.txt</a>`)
	require.Contains(t, html, `href="a%20b&amp;c%3Cd%3E.txt"`)
	require.Contains(t, html, `href="mydir/"`)
}

func TestRenderDirectoryListingHostileNames(t *testing.T) {
	fs := makeListingFS(t, map[string]string{
		"javascript:alert(window.location)":  "x",
		"javascript:alert(document.cookie)/": "",
		"<script>alert(1)<":                  "x",
		`"><img src=x onerror=alert(1)>`:     "x",
		"?C=N&O=A#frag":                      "x",
	})

	html := renderListing(t, fs, "/", sortByNameAsc, Listing{ShowPath: true})

	t.Run("URL schemes", func(t *testing.T) {
		require.NotContains(t, html, `href="javascript:`)
		require.Contains(t, html, `href="./javascript:alert%28window.location%29"`)
		require.Contains(t, html, `href="./javascript:alert%28document.cookie%29/"`)
	})

	t.Run("Markup", func(t *testing.T) {
		require.NotContains(t, html, "<script>")
		require.NotContains(t, html, "<img")
		require.Contains(t, html, `title="&lt;script&gt;alert(1)&lt;">&lt;script&gt;alert(1)&lt;</a>`)
		require.Contains(t, html, `title="&#34;&gt;&lt;img src=x onerror=alert(1)&gt;"`)
	})

	t.Run("Query and fragment", func(t *testing.T) {
		require.Contains(t, html, `href="%3FC=N&amp;O=A%23frag"`)
	})
}

func TestRenderDirectoryListingEscapesPath(t *testing.T) {
	fs := makeListingFS(t, map[string]string{
		"<b>dir/": "",
	})

	html := renderListing(t, fs, "/<b>dir/", sortByNameAsc, Listing{ShowPath: true})

	require.NotContains(t, html, "<b>")
	require.Contains(t, html, "<title>Index of /&lt;b&gt;dir/</title>")
	require.Contains(t, html, "<h1>Index of /&lt;b&gt;dir/</h1>")
}

func TestRenderDirectoryListingParentDirectory(t *testing.T) {
	fs := makeListingFS(t, map[string]string{
		"child/": "",
	})

	rootHTML := renderListing(t, fs, "/", sortByNameAsc, Listing{ShowPath: true})
	require.NotContains(t, rootHTML, `href="../"`)

	childHTML := renderListing(t, fs, "/child/", sortByNameAsc, Listing{ShowPath: true})
	require.Contains(t, childHTML, `<tbody><tr><td colspan="2" class="link"><a href="../" title="..">../</a></td>`)

	hiddenChildHTML := renderListing(t, fs, "/child/", sortByNameAsc, Listing{HideParentDir: true, ShowPath: true})
	require.NotContains(t, hiddenChildHTML, `href="../"`)
}

func TestRenderDirectoryListingShowPath(t *testing.T) {
	fs := makeListingFS(t, nil)

	shown := renderListing(t, fs, "/", sortByNameAsc, Listing{ShowPath: true})
	require.Contains(t, shown, "<h1>Index of")

	hidden := renderListing(t, fs, "/", sortByNameAsc, Listing{ShowPath: false})
	require.NotContains(t, hidden, "<h1>Index of")

	withHeader := renderListing(t, fs, "/", sortByNameAsc, Listing{
		Header:   "<!DOCTYPE html><html><head></head><body><h1>Custom</h1>",
		Footer:   "</body></html>",
		ShowPath: false,
	})
	require.Contains(t, withHeader, "<h1>Custom</h1>")
}

func TestRenderDirectoryListingSortByName(t *testing.T) {
	fs := makeListingFS(t, map[string]string{
		"zebra.txt":  "z",
		"apple.txt":  "a",
		"banana.txt": "b",
	})

	html := renderListing(t, fs, "/", sortByNameAsc, Listing{ShowPath: true})

	apple := strings.Index(html, "apple.txt")
	banana := strings.Index(html, "banana.txt")
	zebra := strings.Index(html, "zebra.txt")
	require.Less(t, apple, banana, "expected alphabetical order")
	require.Less(t, banana, zebra, "expected alphabetical order")
}

func TestSortFileEntriesByDateAndSize(t *testing.T) {
	now := time.Now()
	files := []FileEntry{
		{Name: "a", Size: 10, ModTime: now.Add(-time.Hour)},
		{Name: "b", Size: 30, ModTime: now.Add(-3 * time.Hour)},
		{Name: "c", Size: 20, ModTime: now.Add(-2 * time.Hour)},
	}

	sortFileEntries(files, ListingSortOptions{Field: listingSortByDate, Order: listingSortAsc})
	require.Equal(t, "b", files[0].Name)
	require.Equal(t, "a", files[2].Name)

	sortFileEntries(files, ListingSortOptions{Field: listingSortByDate, Order: listingSortDesc})
	require.Equal(t, "a", files[0].Name)
	require.Equal(t, "b", files[2].Name)

	sortFileEntries(files, ListingSortOptions{Field: listingSortBySize, Order: listingSortAsc})
	require.Equal(t, "a", files[0].Name)
	require.Equal(t, "b", files[2].Name)

	sortFileEntries(files, ListingSortOptions{Field: listingSortBySize, Order: listingSortDesc})
	require.Equal(t, "b", files[0].Name)
	require.Equal(t, "a", files[2].Name)
}

func TestSortFileEntriesDirectoriesFirst(t *testing.T) {
	now := time.Now()
	files := []FileEntry{
		{Name: "b-file", IsDir: false, Size: 30, ModTime: now.Add(-3 * time.Hour)},
		{Name: "a-dir", IsDir: true, Size: 0, ModTime: now.Add(-time.Hour)},
		{Name: "c-file", IsDir: false, Size: 10, ModTime: now.Add(-2 * time.Hour)},
		{Name: "z-dir", IsDir: true, Size: 0, ModTime: now.Add(-4 * time.Hour)},
	}

	combos := []ListingSortOptions{
		{Field: listingSortByName, Order: listingSortAsc},
		{Field: listingSortByName, Order: listingSortDesc},
		{Field: listingSortByDate, Order: listingSortAsc},
		{Field: listingSortByDate, Order: listingSortDesc},
		{Field: listingSortBySize, Order: listingSortAsc},
		{Field: listingSortBySize, Order: listingSortDesc},
	}

	for _, sorting := range combos {
		entries := append([]FileEntry(nil), files...)
		sortFileEntries(entries, sorting)

		require.True(t, entries[0].IsDir && entries[1].IsDir, "directories first for %+v: %+v", sorting, entries)
		require.False(t, entries[2].IsDir || entries[3].IsDir, "files after directories for %+v: %+v", sorting, entries)
	}
}

func TestFormatSize(t *testing.T) {
	tests := []struct {
		size     int64
		expected string
	}{
		{0, "0 B"},
		{1, "1 B"},
		{1023, "1023 B"},
		{1024, "1.0 KiB"},
		{1536, "1.5 KiB"},
		{1024 * 1024, "1.0 MiB"},
	}

	for _, tc := range tests {
		require.Equal(t, tc.expected, formatSize(tc.size), tc.size)
	}
}
