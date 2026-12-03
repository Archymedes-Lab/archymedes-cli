package sandbox

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Search inside a sandbox, for either provider. ripgrep when the image has it; otherwise the
// candidate files are read back and matched here, because "no matches" and "the search never ran"
// look the same to a model. It is the port of packages/core/src/sandbox-search.ts.

var defaultIgnoredDirectories = []string{".git", "node_modules", ".next", "dist", "build", "target", "__pycache__", ".venv", "venv", ".pytest_cache", ".mypy_cache", ".ruff_cache", ".turbo", "vendor", ".archymedes"}

// DefaultIgnoredDirectories is the folders ListFiles leaves out when it is given none.
func DefaultIgnoredDirectories() []string { return slices.Clone(defaultIgnoredDirectories) }

const (
	// DefaultMaxMatches is how many matches SearchText returns when not told.
	DefaultMaxMatches = 200
	// DefaultMaxFilesRead is how many files the no-ripgrep search reads when not told: each one
	// is a round trip.
	DefaultMaxFilesRead = 300
	// maxMatchText is the most of a matching line that is kept, in UTF-16 code units.
	maxMatchText  = 400
	searchTimeout = 30 * time.Second
	// ripgrepMissing is the exit code of a program the image does not have. rg itself exits 0
	// with matches, 1 with none and 2 on an error.
	ripgrepMissing = 127
)

// ListFiles is every file under root, as absolute paths, found with
// `find <root> -type f -not -path */<dir>/* ...`. A nil ignored list means
// DefaultIgnoredDirectories. A find that fails gives no files, not an error.
func ListFiles(ctx context.Context, provider Provider, id, root string, ignored []string) ([]string, error) {
	if ignored == nil {
		ignored = defaultIgnoredDirectories
	}
	args := []string{root, "-type", "f"}
	for _, directory := range ignored {
		args = append(args, "-not", "-path", "*/"+directory+"/*")
	}
	result, err := provider.Run(ctx, id, Command{Program: "find", Args: args, Cwd: root, Timeout: searchTimeout})
	if err != nil {
		return nil, err
	}
	if result.ExitCode != 0 {
		return nil, nil
	}
	var files []string
	for _, line := range strings.Split(result.Stdout, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			files = append(files, line)
		}
	}
	return files, nil
}

// Match is one matching line.
type Match struct {
	// Path is relative to the search root.
	Path string
	Line int
	Text string
}

// SearchOptions is one text search.
type SearchOptions struct {
	// Root is the absolute folder searched.
	Root  string
	Query string
	// Include limits which files count, by path relative to Root. Nil includes every file.
	Include func(relative string) bool
	// Regex reads Query as a regular expression rather than literal text.
	Regex      bool
	IgnoreCase bool
	// MaxMatches is DefaultMaxMatches when zero.
	MaxMatches int
	// MaxFilesRead is DefaultMaxFilesRead when zero.
	MaxFilesRead int
	// IgnoredDirectories is for the no-ripgrep search; nil means DefaultIgnoredDirectories.
	IgnoredDirectories []string
}

var ripgrepLine = regexp.MustCompile(`^(.+?):(\d+):(.*)$`)

// SearchText finds lines that hold the query. No matches is an answer (nil, nil); a real ripgrep
// failure is an error carrying what ripgrep said.
func SearchText(ctx context.Context, provider Provider, id string, options SearchOptions) ([]Match, error) {
	limit := options.MaxMatches
	if limit <= 0 {
		limit = DefaultMaxMatches
	}
	args := []string{"--line-number", "--no-heading", "--color=never"}
	if !options.Regex {
		args = append(args, "--fixed-strings")
	}
	if options.IgnoreCase {
		args = append(args, "--ignore-case")
	}
	args = append(args, "--regexp", options.Query, options.Root)

	result, err := provider.Run(ctx, id, Command{Program: "rg", Args: args, Cwd: options.Root, Timeout: searchTimeout})
	if err != nil {
		return nil, err
	}
	if result.ExitCode == ripgrepMissing {
		return searchByReading(ctx, provider, id, options, limit)
	}
	if result.ExitCode > 1 {
		if message := strings.TrimSpace(result.Stderr); message != "" {
			return nil, errors.New(message)
		}
		return nil, errors.New("search failed")
	}

	var matches []Match
	for _, line := range strings.Split(result.Stdout, "\n") {
		parsed := ripgrepLine.FindStringSubmatch(strings.TrimSuffix(line, "\r"))
		if parsed == nil {
			continue
		}
		relative := relativeTo(options.Root, parsed[1])
		if options.Include != nil && !options.Include(relative) {
			continue
		}
		number, _ := strconv.Atoi(parsed[2])
		matches = append(matches, Match{Path: relative, Line: number, Text: cutUTF16(parsed[3], maxMatchText)})
		if len(matches) >= limit {
			break
		}
	}
	return matches, nil
}

// searchByReading is the no-ripgrep search: the same query, the same include filter, matched here.
func searchByReading(ctx context.Context, provider Provider, id string, options SearchOptions, limit int) ([]Match, error) {
	var matcher *regexp.Regexp
	if options.Regex || options.IgnoreCase {
		pattern := options.Query
		if !options.Regex {
			pattern = regexp.QuoteMeta(pattern)
		}
		if options.IgnoreCase {
			pattern = "(?i)" + pattern
		}
		compiled, err := regexp.Compile(pattern)
		if err != nil {
			return nil, err
		}
		matcher = compiled
	}
	files, err := ListFiles(ctx, provider, id, options.Root, options.IgnoredDirectories)
	if err != nil {
		return nil, err
	}
	maxFiles := options.MaxFilesRead
	if maxFiles <= 0 {
		maxFiles = DefaultMaxFilesRead
	}
	if len(files) > maxFiles {
		files = files[:maxFiles]
	}
	var matches []Match
	for _, file := range files {
		relative := relativeTo(options.Root, file)
		if options.Include != nil && !options.Include(relative) {
			continue
		}
		content, err := provider.ReadFile(ctx, id, file)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			continue // an unreadable file is passed over, as ripgrep would pass over it
		}
		for index, line := range strings.Split(string(content), "\n") {
			found := false
			if matcher != nil {
				found = matcher.MatchString(line)
			} else {
				found = strings.Contains(line, options.Query)
			}
			if !found {
				continue
			}
			matches = append(matches, Match{Path: relative, Line: index + 1, Text: cutUTF16(line, maxMatchText)})
			if len(matches) >= limit {
				return matches, nil
			}
		}
	}
	return matches, nil
}

func relativeTo(root, absolute string) string {
	if strings.HasPrefix(absolute, root+"/") {
		return absolute[len(root)+1:]
	}
	return absolute
}

// cutUTF16 keeps the first limit UTF-16 code units of text, never splitting a character.
func cutUTF16(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	units := 0
	for index, r := range text {
		size := 1
		if r > 0xFFFF {
			size = 2
		}
		if units+size > limit {
			return text[:index]
		}
		units += size
	}
	return text
}
