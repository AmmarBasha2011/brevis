package from

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	core "brevis.sh/brevis/sdk/internal/core"
)

func writeFile(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func le(t *testing.T, f Files) ([]core.Envelope, error) {
	t.Helper()
	seq, err := f.Read(context.Background(), core.ReadOptions{})
	if err != nil {
		return nil, err
	}
	var out []core.Envelope
	for env, err := range seq {
		if err != nil {
			return out, err
		}
		out = append(out, env)
	}
	return out, nil
}

func TestFilesLeNDJSONLocal(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "a.ndjson", "{\"id\":1}\n{\"id\":2}\n")

	got, err := le(t, Files{Path: filepath.Join(dir, "*.ndjson")})
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("%d records, want 2", len(got))
	}
}

// The order is a contract: a positional Key depends on it, and without it the
// same record's ingestion_id changes between runs.
func TestFilesReadsInDeterministicOrder(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "c.ndjson", `{"n":"c"}`+"\n")
	writeFile(t, dir, "a.ndjson", `{"n":"a"}`+"\n")
	writeFile(t, dir, "b.ndjson", `{"n":"b"}`+"\n")

	for i := 0; i < 5; i++ {
		got, err := le(t, Files{Path: filepath.Join(dir, "*.ndjson")})
		if err != nil {
			t.Fatal(err)
		}
		var order []string
		for _, e := range got {
			order = append(order, e.Payload.(map[string]any)["n"].(string))
		}
		if strings.Join(order, "") != "abc" {
			t.Fatalf("order = %v, want a,b,c on every run", order)
		}
	}
}

func TestFilesReadsCSVWithAHeader(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "p.csv", "name,age\nana,30\nbeto,41\n")

	got, err := le(t, Files{Path: filepath.Join(dir, "*.csv"), Format: core.FormatCSV})
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("%d records, want 2", len(got))
	}
	// The CSV decoder yields map[string]any -- the same record model as every
	// other source. It used to yield map[string]string, and that meant no
	// transformer worked on a CSV at all.
	if got[0].Payload.(map[string]any)["name"] != "ana" {
		t.Errorf("the first line did not become a record: %v", got[0].Payload)
	}
}

func TestFilesDecompressesGzipByExtension(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.ndjson.gz"), gzipped(t, "{\"id\":1}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	got, err := le(t, Files{Path: filepath.Join(dir, "*.gz")})
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("%d records, want 1", len(got))
	}
}

// A .gz that is not gzip has to fail naming the file, not as "invalid JSON"
// further down.
func TestFilesInvalidGzipNamesTheFile(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "fake.ndjson.gz", "this is not gzip")

	_, err := le(t, Files{Path: filepath.Join(dir, "*.gz")})
	if err == nil {
		t.Fatal("a .gz that is not gzip has to fail")
	}
	if !strings.Contains(err.Error(), "fake.ndjson.gz") || !strings.Contains(err.Error(), "gzip") {
		t.Errorf("the error must name the file and the problem: %v", err)
	}
}

// An empty directory is a result, not a failure -- for the same reason a 204 is
// not.
func TestFilesAnEmptyDirectoryIsNotAFailure(t *testing.T) {
	got, err := le(t, Files{Path: filepath.Join(t.TempDir(), "*.ndjson")})
	if err != nil {
		t.Fatalf("a directory with no files is an empty window: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("%d records from an empty directory", len(got))
	}
}

// The path and the backend have to match, and the error names both.
func TestFilesRefusesAPathWithNoStore(t *testing.T) {
	_, err := Files{Path: "s3://bucket/x/*.ndjson"}.Read(context.Background(), core.ReadOptions{})
	if err == nil {
		t.Fatal("an s3:// path without a Store cannot be read")
	}
	for _, wants := range []string{"s3", "Store"} {
		if !strings.Contains(err.Error(), wants) {
			t.Errorf("the error does not mention %q: %v", wants, err)
		}
	}
}

func TestFilesRefusesAStoreForAnotherScheme(t *testing.T) {
	_, err := Files{Path: "gs://b/x/*.ndjson", Store: fake{"s3"}}.
		Read(context.Background(), core.ReadOptions{})
	if err == nil {
		t.Fatal("an S3 Store does not serve a gs:// path")
	}
	if !strings.Contains(err.Error(), "gs") || !strings.Contains(err.Error(), "s3") {
		t.Errorf("the error must name both sides: %v", err)
	}
}

func TestFilesCountsTheBytesRead(t *testing.T) {
	dir := t.TempDir()
	body := "{\"id\":1}\n{\"id\":2}\n"
	writeFile(t, dir, "a.ndjson", body)

	stats := &core.Stats{}
	seq, err := Files{Path: filepath.Join(dir, "*.ndjson")}.
		Read(context.Background(), core.ReadOptions{Stats: stats})
	if err != nil {
		t.Fatal(err)
	}
	for _, err := range seq {
		if err != nil {
			t.Fatalf("reading: %v", err)
		}
	}

	if stats.Bytes != int64(len(body)) {
		t.Errorf("Stats.Bytes = %d, want %d", stats.Bytes, len(body))
	}
	if stats.Pages != 1 {
		t.Errorf("Stats.Pages = %d; a file is a page", stats.Pages)
	}
}

// The preview holds for every driver, not only for HTTP -- otherwise
// ReadOptions.Preview would be a dead field here.
func TestFilesHonorThePreview(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "a.ndjson", "{\"id\":1,\"n\":\"alpha\"}\n{\"id\":2,\"n\":\"beta\"}\n")

	var out strings.Builder
	seq, err := Files{Path: filepath.Join(dir, "*.ndjson")}.Read(context.Background(),
		core.ReadOptions{Preview: 5, PreviewWriter: &out})
	if err != nil {
		t.Fatal(err)
	}
	for _, err := range seq {
		if err != nil {
			t.Fatalf("reading: %v", err)
		}
	}

	if !strings.Contains(out.String(), "alpha") || !strings.Contains(out.String(), "2 rows") {
		t.Errorf("the preview did not come out:\n%s", out.String())
	}
}

type fake struct{ schema string }

func (f fake) Scheme() string                                              { return f.schema }
func (f fake) List(context.Context, string, string) ([]string, error)      { return nil, nil }
func (f fake) Open(context.Context, string, string) (io.ReadCloser, error) { return nil, nil }
func (f fake) Create(context.Context, string, string, io.Reader) error     { return nil }

func gzipped(t *testing.T, s string) []byte {
	t.Helper()
	var b bytes.Buffer
	w := gzip.NewWriter(&b)
	if _, err := w.Write([]byte(s)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}
