// Package s3dump holds the object archive format and the object filters that
// spx admin s3 dump and load use.
package s3dump

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// ErrInvalidSource is returned for a source that is not s3://, s3://bucket or
// s3://bucket/prefix.
var ErrInvalidSource = errors.New("invalid source")

// FilterAction is the effect of a filter rule on a path that matches it.
type FilterAction string

const (
	FilterInclude FilterAction = "include"
	FilterExclude FilterAction = "exclude"
)

// FilterRule is one --include or --exclude argument.
type FilterRule struct {
	Action  FilterAction `json:"action"`
	Pattern string       `json:"pattern"`
}

// Source is a dump source: no bucket means every bucket of the account.
type Source struct {
	Bucket string
	Prefix string
}

// ParseSource parses s3://, s3://bucket or s3://bucket/prefix. The prefix
// keeps its trailing slash, if it has one.
func ParseSource(uri string) (Source, error) {
	rest, ok := strings.CutPrefix(uri, "s3://")
	if !ok {
		return Source{}, fmt.Errorf("%w: %q does not start with s3://", ErrInvalidSource, uri)
	}
	bucket, prefix, _ := strings.Cut(rest, "/")
	if bucket == "" && prefix != "" {
		return Source{}, fmt.Errorf("%w: %q has a prefix but no bucket", ErrInvalidSource, uri)
	}
	return Source{Bucket: bucket, Prefix: prefix}, nil
}

// String returns the source as an s3:// URI.
func (s Source) String() string {
	if s.Bucket == "" {
		return "s3://"
	}
	if s.Prefix == "" {
		return "s3://" + s.Bucket + "/"
	}
	return "s3://" + s.Bucket + "/" + s.Prefix
}

// ListPrefix is the prefix to list the source with. A prefix source is a
// directory, so it gets a trailing slash, as aws s3 sync gives it.
func (s Source) ListPrefix() string {
	if s.Prefix == "" || strings.HasSuffix(s.Prefix, "/") {
		return s.Prefix
	}
	return s.Prefix + "/"
}

// root is the directory that filter patterns are relative to. A bucket source
// gets a trailing slash and a prefix source is used as given, as the AWS CLI
// does for a directory operation.
func (s Source) root() string {
	if s.Bucket == "" {
		return ""
	}
	return s.Bucket + "/" + s.Prefix
}

// Filter selects objects with the rules of aws s3 sync --include and
// --exclude: the last rule that matches decides, and no match includes.
type Filter struct {
	rules []compiledRule
}

type compiledRule struct {
	include bool
	glob    string
	re      *regexp.Regexp
}

// NewFilter compiles rules, in command-line order, relative to source.
func NewFilter(source Source, rules []FilterRule) (*Filter, error) {
	root := source.root()
	f := &Filter{rules: make([]compiledRule, 0, len(rules))}
	for _, r := range rules {
		var include bool
		switch r.Action {
		case FilterInclude:
			include = true
		case FilterExclude:
		default:
			return nil, fmt.Errorf("filter %q: unknown action %q", r.Pattern, r.Action)
		}
		glob := joinPath(root, r.Pattern)
		re, err := regexp.Compile(translateGlob(glob))
		if err != nil {
			return nil, fmt.Errorf("filter %q: %w", r.Pattern, err)
		}
		f.rules = append(f.rules, compiledRule{include: include, glob: glob, re: re})
	}
	return f, nil
}

// Match reports whether the object bucket/key is selected.
func (f *Filter) Match(bucket, key string) bool {
	path := bucket + "/" + key
	selected := true
	for _, r := range f.rules {
		if r.re.MatchString(path) {
			selected = r.include
		}
	}
	return selected
}

// ExcludesBucket reports whether the rules exclude every key of bucket: an
// exclude rule covers the whole bucket and no later include rule can match a
// key in it. It answers false when it cannot tell, so no bucket is lost.
func (f *Filter) ExcludesBucket(bucket string) bool {
	dir := bucket + "/"
	for i := len(f.rules) - 1; i >= 0; i-- {
		r := f.rules[i]
		lit, rest := literalPrefix(r.glob)
		if r.include {
			if strings.HasPrefix(dir, lit) || strings.HasPrefix(lit, dir) {
				return false
			}
			continue
		}
		if strings.Trim(rest, "*") == "" && rest != "" && strings.HasPrefix(dir, lit) {
			return true
		}
	}
	return false
}

// literalPrefix splits a glob before its first special character.
func literalPrefix(glob string) (string, string) {
	if i := strings.IndexAny(glob, "*?["); i >= 0 {
		return glob[:i], glob[i:]
	}
	return glob, ""
}

// joinPath joins as Python's posixpath.join does for two parts: an absolute
// pattern replaces the root.
func joinPath(root, pattern string) string {
	switch {
	case strings.HasPrefix(pattern, "/"):
		return pattern
	case root == "" || strings.HasSuffix(root, "/"):
		return root + pattern
	default:
		return root + "/" + pattern
	}
}

// translateGlob converts a pattern to an anchored regular expression with the
// rules of Python's fnmatch.translate, which the AWS CLI uses.
func translateGlob(pat string) string {
	p := []rune(pat)
	n := len(p)
	var b strings.Builder
	b.WriteString(`(?s)\A`)
	lastStar := false
	for i := 0; i < n; {
		c := p[i]
		i++
		switch c {
		case '*':
			if !lastStar {
				b.WriteString(".*")
			}
			lastStar = true
			continue
		case '?':
			b.WriteString(".")
		case '[':
			class, next, ok := translateClass(p, i)
			if !ok {
				b.WriteString(`\[`)
				break
			}
			b.WriteString(class)
			i = next
		default:
			b.WriteString(regexp.QuoteMeta(string(c)))
		}
		lastStar = false
	}
	b.WriteString(`\z`)
	return b.String()
}

// translateClass translates the set that starts at p[i], after the '['. It
// returns false when the set has no closing ']', so the '[' is a literal.
func translateClass(p []rune, i int) (string, int, bool) {
	n := len(p)
	j := i
	if j < n && p[j] == '!' {
		j++
	}
	if j < n && p[j] == ']' {
		j++
	}
	for j < n && p[j] != ']' {
		j++
	}
	if j >= n {
		return "", 0, false
	}

	chunks := classChunks(p, i, j)
	var total int
	for _, c := range chunks {
		total += len(c)
	}
	total += len(chunks) - 1
	switch {
	case total <= 0:
		return `[^\x00-\x{10FFFF}]`, j + 1, true
	case total == 1 && len(chunks[0]) == 1 && chunks[0][0] == '!':
		return ".", j + 1, true
	}

	var b strings.Builder
	b.WriteByte('[')
	for k, chunk := range chunks {
		if k > 0 {
			b.WriteByte('-')
		}
		for m, r := range chunk {
			if k == 0 && m == 0 && r == '!' {
				b.WriteByte('^')
				continue
			}
			b.WriteString(classLiteral(r))
		}
	}
	b.WriteByte(']')
	return b.String(), j + 1, true
}

// classChunks splits the set p[i:j] at its range hyphens and drops reversed
// ranges, as fnmatch._translate does. The last rune of one chunk and the first
// rune of the next are the ends of a range.
func classChunks(p []rune, i, j int) [][]rune {
	stuff := p[i:j]
	if !containsRune(stuff, '-') {
		return [][]rune{append([]rune(nil), stuff...)}
	}
	var chunks [][]rune
	k := i + 1
	if p[i] == '!' {
		k = i + 2
	}
	for {
		k = indexRune(p, '-', k, j)
		if k < 0 {
			break
		}
		chunks = append(chunks, append([]rune(nil), p[i:k]...))
		i = k + 1
		k += 3
	}
	if chunk := p[i:j]; len(chunk) > 0 {
		chunks = append(chunks, append([]rune(nil), chunk...))
	} else {
		chunks[len(chunks)-1] = append(chunks[len(chunks)-1], '-')
	}
	for k := len(chunks) - 1; k > 0; k-- {
		prev, cur := chunks[k-1], chunks[k]
		if prev[len(prev)-1] > cur[0] {
			merged := append(append([]rune(nil), prev[:len(prev)-1]...), cur[1:]...)
			chunks[k-1] = merged
			chunks = append(chunks[:k], chunks[k+1:]...)
		}
	}
	return chunks
}

// classLiteral escapes r so that it is a literal in a character class.
func classLiteral(r rune) string {
	alnum := 'a' <= r && r <= 'z' || 'A' <= r && r <= 'Z' || '0' <= r && r <= '9'
	if r < 0x80 && !alnum {
		if r < 0x20 || r == 0x7f {
			return fmt.Sprintf(`\x{%x}`, r)
		}
		return `\` + string(r)
	}
	return string(r)
}

func containsRune(s []rune, r rune) bool {
	return indexRune(s, r, 0, len(s)) >= 0
}

// indexRune is Python's str.find(r, from, to) over runes.
func indexRune(s []rune, r rune, from, to int) int {
	for k := from; k < to && k < len(s); k++ {
		if s[k] == r {
			return k
		}
	}
	return -1
}
