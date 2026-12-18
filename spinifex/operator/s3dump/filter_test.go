package s3dump_test

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mulgadc/spinifex/spinifex/operator/s3dump"
	testpredastore "github.com/mulgadc/spinifex/tests/fixtures/predastore"
)

// filterBucket holds filterKeys in the AWS CLI conformance test.
const filterBucket = "s3dump-filters"

// filterKeys is the fixture tree. dirx/ and dir.txt share the string prefix
// of dir/, so a prefix source shows that the source is a directory.
var filterKeys = []string{
	"Upper.TXT",
	"a.txt",
	"b.log",
	"c-.txt",
	"c1.txt",
	"c2.txt",
	"cx.txt",
	"dir.txt",
	"dir/a.txt",
	"dir/b.log",
	"dir/sub/a.txt",
	"dir/sub/deep/z.txt",
	"dirx/a.txt",
	"lit[1].txt",
}

func inc(p string) s3dump.FilterRule {
	return s3dump.FilterRule{Action: s3dump.FilterInclude, Pattern: p}
}

func exc(p string) s3dump.FilterRule {
	return s3dump.FilterRule{Action: s3dump.FilterExclude, Pattern: p}
}

func without(drop ...string) []string {
	var out []string
	for _, k := range filterKeys {
		if !slices.Contains(drop, k) {
			out = append(out, k)
		}
	}
	return out
}

type filterCase struct {
	name   string
	prefix string // source prefix in filterBucket; "-" means no trailing slash on the bucket
	rules  []s3dump.FilterRule
	want   []string
}

var filterCases = []filterCase{
	{name: "bucket root, no filters", prefix: "", want: filterKeys},
	{name: "bucket root without slash, star crosses slash", prefix: "-", rules: []s3dump.FilterRule{exc("*.log")},
		want: without("b.log", "dir/b.log")},
	{name: "last match includes", rules: []s3dump.FilterRule{exc("*"), inc("*.log")},
		want: []string{"b.log", "dir/b.log"}},
	{name: "last match excludes", rules: []s3dump.FilterRule{inc("*.log"), exc("*")},
		want: nil},
	{name: "include inside an excluded directory", rules: []s3dump.FilterRule{exc("dir/*"), inc("dir/sub/*")},
		want: without("dir/a.txt", "dir/b.log")},
	{name: "question mark is one character", rules: []s3dump.FilterRule{exc("*"), inc("c?.txt"), inc("dir/?.txt")},
		want: []string{"c-.txt", "c1.txt", "c2.txt", "cx.txt", "dir/a.txt"}},
	{name: "set", rules: []s3dump.FilterRule{exc("c[12].txt")},
		want: without("c1.txt", "c2.txt")},
	{name: "negated set", rules: []s3dump.FilterRule{exc("*"), inc("c[!12].txt")},
		want: []string{"c-.txt", "cx.txt"}},
	{name: "range", rules: []s3dump.FilterRule{exc("*"), inc("[a-c].*")},
		want: []string{"a.txt", "b.log"}},
	{name: "bracket as a literal", rules: []s3dump.FilterRule{exc("lit[[]1].txt")},
		want: without("lit[1].txt")},
	{name: "empty exclude matches only the root", rules: []s3dump.FilterRule{exc("")},
		want: filterKeys},
	{name: "empty include selects no key", rules: []s3dump.FilterRule{exc("*"), inc("")},
		want: nil},
	{name: "empty exclude on a prefix source", prefix: "dir", rules: []s3dump.FilterRule{exc("")},
		want: []string{"dir/a.txt", "dir/b.log", "dir/sub/a.txt", "dir/sub/deep/z.txt"}},
	{name: "absolute pattern matches nothing", rules: []s3dump.FilterRule{exc("/dir/*")},
		want: filterKeys},
	{name: "case sensitive", rules: []s3dump.FilterRule{exc("*.txt")}, prefix: "",
		want: []string{"Upper.TXT", "b.log", "dir/b.log"}},
	{name: "prefix without slash is a directory", prefix: "dir",
		want: []string{"dir/a.txt", "dir/b.log", "dir/sub/a.txt", "dir/sub/deep/z.txt"}},
	{name: "prefix without slash, relative pattern", prefix: "dir", rules: []s3dump.FilterRule{exc("*"), inc("sub/*")},
		want: []string{"dir/sub/a.txt", "dir/sub/deep/z.txt"}},
	{name: "prefix with slash, relative pattern", prefix: "dir/", rules: []s3dump.FilterRule{exc("sub/*")},
		want: []string{"dir/a.txt", "dir/b.log"}},
	{name: "prefix, pattern with the prefix matches nothing", prefix: "dir/", rules: []s3dump.FilterRule{exc("dir/*")},
		want: []string{"dir/a.txt", "dir/b.log", "dir/sub/a.txt", "dir/sub/deep/z.txt"}},
}

// sourceURI is the s3:// source of a case in bucket.
func (c filterCase) sourceURI(bucket string) string {
	if c.prefix == "-" {
		return "s3://" + bucket
	}
	return "s3://" + bucket + "/" + c.prefix
}

// selectKeys lists keys as a dump lists a source and applies the filter.
func selectKeys(t *testing.T, c filterCase) []string {
	t.Helper()
	src, err := s3dump.ParseSource(c.sourceURI(filterBucket))
	require.NoError(t, err)
	f, err := s3dump.NewFilter(src, c.rules)
	require.NoError(t, err)
	var got []string
	for _, k := range filterKeys {
		if strings.HasPrefix(k, src.ListPrefix()) && f.Match(filterBucket, k) {
			got = append(got, k)
		}
	}
	return got
}

func TestFilterCases(t *testing.T) {
	for _, c := range filterCases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, selectKeys(t, c))
		})
	}
}

func TestFilterAllBucketsSource(t *testing.T) {
	src, err := s3dump.ParseSource("s3://")
	require.NoError(t, err)
	f, err := s3dump.NewFilter(src, []s3dump.FilterRule{exc("logs/*"), inc("logs/keep/*")})
	require.NoError(t, err)

	assert.True(t, f.Match("data", "logs/a"), "a pattern is relative to the bucket list, so logs/* names a bucket")
	assert.False(t, f.Match("logs", "a"))
	assert.True(t, f.Match("logs", "keep/a"))
}

func TestFilterRefusesUnknownAction(t *testing.T) {
	_, err := s3dump.NewFilter(s3dump.Source{}, []s3dump.FilterRule{{Action: "drop", Pattern: "*"}})
	require.Error(t, err)
}

func TestParseSource(t *testing.T) {
	for _, tc := range []struct {
		uri, bucket, prefix, list, str string
	}{
		{"s3://", "", "", "", "s3://"},
		{"s3://b", "b", "", "", "s3://b/"},
		{"s3://b/", "b", "", "", "s3://b/"},
		{"s3://b/p", "b", "p", "p/", "s3://b/p"},
		{"s3://b/p/q/", "b", "p/q/", "p/q/", "s3://b/p/q/"},
	} {
		src, err := s3dump.ParseSource(tc.uri)
		require.NoError(t, err, tc.uri)
		assert.Equal(t, s3dump.Source{Bucket: tc.bucket, Prefix: tc.prefix}, src, tc.uri)
		assert.Equal(t, tc.list, src.ListPrefix(), tc.uri)
		assert.Equal(t, tc.str, src.String(), tc.uri)
	}
	for _, uri := range []string{"", "b/p", "s3:///p", "http://b"} {
		_, err := s3dump.ParseSource(uri)
		require.ErrorIs(t, err, s3dump.ErrInvalidSource, uri)
	}
}

// TestFilterMatchesAWSCLI runs each case through aws s3 sync --dryrun, from
// a Predastore bucket and from the local tree, and requires the CLI to select
// the same keys as our filter.
func TestFilterMatchesAWSCLI(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("starts a Predastore fixture")
	}
	if _, err := exec.LookPath("aws"); err != nil {
		t.Skip("aws CLI is not installed")
	}
	fx := testpredastore.Start(t)
	cli := newAWSCLI(t, fx)

	// The setup goes through the SDK: each aws CLI start costs about a
	// second of CPU, and only the dry runs below are under test.
	client := s3.New(s3.Options{
		Region:       fx.Region,
		BaseEndpoint: aws.String("https://" + fx.Host),
		UsePathStyle: true,
		Credentials:  credentials.NewStaticCredentialsProvider(fx.AccessKey, fx.SecretKey, ""),
	})
	destBucket := filterBucket + "-dest"
	for _, b := range []string{filterBucket, destBucket} {
		_, err := client.CreateBucket(t.Context(), &s3.CreateBucketInput{Bucket: aws.String(b)})
		// The fixture lives for the test binary, so a repeated run finds its buckets.
		if _, owned := errors.AsType[*types.BucketAlreadyOwnedByYou](err); !owned {
			require.NoError(t, err)
		}
	}
	tree := t.TempDir()
	for _, k := range filterKeys {
		p := filepath.Join(tree, filepath.FromSlash(k))
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o750))
		require.NoError(t, os.WriteFile(p, []byte(k), 0o600))
		_, err := client.PutObject(t.Context(), &s3.PutObjectInput{Bucket: aws.String(filterBucket), Key: aws.String(k), Body: strings.NewReader(k)})
		require.NoError(t, err)
	}

	for i, c := range filterCases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			args := filterArgs(c.rules)
			ours := selectKeys(t, c)

			out := cli.sync(t, c.sourceURI(filterBucket), t.TempDir(), args)
			assert.Equal(t, ours, downloadKeys(t, out, filterBucket), "bucket source")

			local, keyPrefix := tree, ""
			switch c.prefix {
			case "":
				local += string(filepath.Separator)
			case "-":
			default:
				local = filepath.Join(tree, filepath.FromSlash(c.prefix))
				keyPrefix = strings.TrimSuffix(c.prefix, "/") + "/"
				if strings.HasSuffix(c.prefix, "/") {
					local += string(filepath.Separator)
				}
			}
			dest := "s3://" + destBucket + "/case" + strconv.Itoa(i) + "/"
			out = cli.sync(t, local, dest, args)
			assert.Equal(t, ours, uploadKeys(t, out, dest, keyPrefix), "local source")
		})
	}
}

func filterArgs(rules []s3dump.FilterRule) []string {
	var args []string
	for _, r := range rules {
		args = append(args, "--"+string(r.Action), r.Pattern)
	}
	return args
}

// downloadKeys returns the sorted source keys of the dry-run download lines.
func downloadKeys(t *testing.T, out, bucket string) []string {
	t.Helper()
	return dryrunKeys(t, out, "(dryrun) download: ", func(src, _ string) string {
		key, ok := strings.CutPrefix(src, "s3://"+bucket+"/")
		require.True(t, ok, src)
		return key
	})
}

// uploadKeys maps the destinations of the dry-run upload lines under dest
// back to source keys with keyPrefix, and sorts them.
func uploadKeys(t *testing.T, out, dest, keyPrefix string) []string {
	t.Helper()
	return dryrunKeys(t, out, "(dryrun) upload: ", func(_, dst string) string {
		rel, ok := strings.CutPrefix(dst, dest)
		require.True(t, ok, dst)
		return keyPrefix + rel
	})
}

func dryrunKeys(t *testing.T, out, linePrefix string, key func(src, dst string) string) []string {
	t.Helper()
	var keys []string
	for line := range strings.Lines(out) {
		rest, ok := strings.CutPrefix(strings.TrimSpace(line), linePrefix)
		if !ok {
			continue
		}
		src, dst, ok := strings.Cut(rest, " to ")
		require.True(t, ok, line)
		keys = append(keys, key(src, dst))
	}
	slices.Sort(keys)
	return keys
}

type awsCLI struct {
	endpoint string
	env      []string
}

// newAWSCLI runs the aws CLI against the fixture only: it reads no profile,
// config or credential file of the user.
func newAWSCLI(t *testing.T, fx *testpredastore.Fixture) *awsCLI {
	t.Helper()
	home := t.TempDir()
	return &awsCLI{
		endpoint: "https://" + fx.Host,
		env: []string{
			"PATH=" + os.Getenv("PATH"),
			"HOME=" + home,
			"AWS_CONFIG_FILE=" + filepath.Join(home, "config"),
			"AWS_SHARED_CREDENTIALS_FILE=" + filepath.Join(home, "credentials"),
			"AWS_ACCESS_KEY_ID=" + fx.AccessKey,
			"AWS_SECRET_ACCESS_KEY=" + fx.SecretKey,
			"AWS_DEFAULT_REGION=" + fx.Region,
			"AWS_CA_BUNDLE=" + os.Getenv("SSL_CERT_FILE"),
			"AWS_PAGER=",
		},
	}
}

func (a *awsCLI) run(t *testing.T, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "aws", append(args, "--endpoint-url", a.endpoint)...)
	cmd.Env = a.env
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "aws %s: %s", strings.Join(args, " "), out)
	return string(out)
}

func (a *awsCLI) sync(t *testing.T, src, dst string, filterArgs []string) string {
	t.Helper()
	return a.run(t, append([]string{"s3", "sync", "--dryrun", "--no-progress", src, dst}, filterArgs...)...)
}

// TestFilterGlobEdgeCases holds results that Python's fnmatch gives, which
// the AWS CLI uses: reversed ranges are empty, a ']' first in a set is a
// literal, '^' does not negate, and an unclosed '[' is a literal.
func TestFilterGlobEdgeCases(t *testing.T) {
	for _, tc := range []struct {
		pattern, key string
		want         bool
	}{
		{"[z-a]", "z", false},
		{"[z-a]", "a", false},
		{"[!z-a]", "q", true},
		{"[a-c-e]", "-", true},
		{"[a-c-e]", "d", false},
		{"[a-c-e]", "e", true},
		{"[]]", "]", true},
		{"[!]]", "]", false},
		{"[!]]", "x", true},
		{"x[1", "x[1", true},
		{"[^a]", "^", true},
		{"[^a]", "b", false},
		{`[\]`, `\`, true},
		{"[a-]", "-", true},
		{"[-a]", "-", true},
		{"*.t?t", "d/x.txt", true},
		{"[!/]", "/", false},
		{"[--0]", "/", true},
		{"a**b", "a/x/b", true},
	} {
		f, err := s3dump.NewFilter(s3dump.Source{Bucket: "b"}, []s3dump.FilterRule{inc("*"), exc(tc.pattern)})
		require.NoError(t, err)
		assert.Equal(t, !tc.want, f.Match("b", tc.key), "pattern %q key %q", tc.pattern, tc.key)
	}
}

func TestFilterExcludesBucket(t *testing.T) {
	for _, tc := range []struct {
		rules  []s3dump.FilterRule
		bucket string
		want   bool
	}{
		{nil, "w1", false},
		{[]s3dump.FilterRule{exc("*")}, "w1", true},
		{[]s3dump.FilterRule{exc("w1/*")}, "w1", true},
		{[]s3dump.FilterRule{exc("w1/*")}, "w10", false},
		{[]s3dump.FilterRule{exc("w1*")}, "w10", true},
		{[]s3dump.FilterRule{exc("w1/**")}, "w1", true},
		{[]s3dump.FilterRule{exc("w1/a*")}, "w1", false},
		{[]s3dump.FilterRule{exc("w?/*")}, "w1", false},
		{[]s3dump.FilterRule{exc("w1/")}, "w1", false},
		{[]s3dump.FilterRule{exc("w1/*"), inc("w1/keep")}, "w1", false},
		{[]s3dump.FilterRule{exc("*"), inc("w2/*")}, "w1", true},
		{[]s3dump.FilterRule{exc("*"), inc("w*")}, "w1", false},
		{[]s3dump.FilterRule{inc("w1/*"), exc("w1/*")}, "w1", true},
	} {
		f, err := s3dump.NewFilter(s3dump.Source{}, tc.rules)
		require.NoError(t, err)
		got := f.ExcludesBucket(tc.bucket)
		assert.Equal(t, tc.want, got, "%v %s", tc.rules, tc.bucket)
		if got {
			for _, key := range []string{"", "a", "keep", "x/y/z"} {
				assert.False(t, f.Match(tc.bucket, key), "%v excludes the bucket but selects %s", tc.rules, key)
			}
		}
	}
}
