package imgimport

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	digest "github.com/opencontainers/go-digest"
	specs "github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

func buildTestOCITar(t *testing.T, annotations map[string]string, extraEntries ...func(*tar.Writer)) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)

	blobData := []byte(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json"}`)
	sum := sha256.Sum256(blobData)
	hexSum := hex.EncodeToString(sum[:])
	dgst := digest.NewDigestFromEncoded(digest.SHA256, hexSum)

	writeEntry := func(name string, body []byte) {
		if err := tw.WriteHeader(&tar.Header{
			Typeflag: tar.TypeReg,
			Name:     name,
			Size:     int64(len(body)),
			Mode:     0o644,
		}); err != nil {
			t.Fatalf("write header %s: %v", name, err)
		}
		if _, err := tw.Write(body); err != nil {
			t.Fatalf("write body %s: %v", name, err)
		}
	}

	writeEntry(ocispec.ImageLayoutFile, []byte(`{"imageLayoutVersion":"1.0.0"}`))
	writeEntry("blobs/sha256/"+hexSum, blobData)

	idx := ocispec.Index{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: ocispec.MediaTypeImageIndex,
		Manifests: []ocispec.Descriptor{
			{
				MediaType:   ocispec.MediaTypeImageManifest,
				Digest:      dgst,
				Size:        int64(len(blobData)),
				Annotations: annotations,
			},
		},
	}
	idxBytes, err := json.Marshal(idx)
	if err != nil {
		t.Fatalf("marshal index: %v", err)
	}
	writeEntry(ocispec.ImageIndexFile, idxBytes)

	for _, fn := range extraEntries {
		fn(tw)
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}
	return buf.Bytes(), dgst.String()
}

func TestValidateImageName(t *testing.T) {
	valid := []string{
		"teknoir.local/gps-map:v1",
		"teknoir.local/a:1",
		"teknoir.local/app_1.2-beta:sha-abcd1234",
		"teknoir.local/dash:20261214.1",
	}
	for _, name := range valid {
		if err := ValidateImageName(name); err != nil {
			t.Errorf("ValidateImageName(%q) unexpected error: %v", name, err)
		}
	}

	invalid := []string{
		"",
		"docker.io/rancher/mirrored-coredns-coredns:1.14.3",
		"docker.io/rancher/klipper-helm:v0.9.3-build20250101",
		"localhost:5000/app:v1",
		"teknoir.local/app",
		"teknoir.local/app:",
		"teknoir.local/:v1",
		"teknoir.local/ns/app:v1",
		"teknoir.local/app:v1@sha256:" + strings.Repeat("a", 64),
		"teknoir.local/a..b:v1",
		"teknoir.local/app:v1..v2",
		"teknoir.local/-app:v1",
		"teknoir.local/app-:v1",
		"teknoir.local/App:v1",
		"TEKNOIR.LOCAL/app:v1",
		"teknoir.local/app:.hidden",
		"teknoir.local/app:-bad",
	}
	for _, name := range invalid {
		if err := ValidateImageName(name); err == nil {
			t.Errorf("ValidateImageName(%q) = nil, want error", name)
		}
	}
}

func TestSanitizeOCITarStripsPoisonedAnnotations(t *testing.T) {
	raw, _ := buildTestOCITar(t, map[string]string{
		"io.containerd.image.name":          "docker.io/rancher/mirrored-coredns-coredns:1.14.3",
		"org.opencontainers.image.ref.name": "docker.io/rancher/klipper-helm:v0.9.0",
		"custom.attacker/label":             "evil",
	})

	var out bytes.Buffer
	n, err := SanitizeOCITar(bytes.NewReader(raw), &out, "teknoir.local/demo:v1", 10<<20)
	if err != nil {
		t.Fatalf("SanitizeOCITar failed: %v", err)
	}
	if n != int64(len(raw)) {
		t.Errorf("bytes read = %d, want %d", n, len(raw))
	}

	// Inspect the sanitized index.json: only io.containerd.image.name=teknoir.local/demo:v1 may exist.
	tr := tar.NewReader(&out)
	var foundIndex bool
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("read sanitized tar: %v", err)
		}
		if hdr.Name == ocispec.ImageIndexFile {
			foundIndex = true
			data, _ := io.ReadAll(tr)
			var idx ocispec.Index
			if err := json.Unmarshal(data, &idx); err != nil {
				t.Fatalf("parse sanitized index: %v", err)
			}
			if len(idx.Manifests) != 1 {
				t.Fatalf("manifests len = %d, want 1", len(idx.Manifests))
			}
			ann := idx.Manifests[0].Annotations
			if len(ann) != 1 || ann["io.containerd.image.name"] != "teknoir.local/demo:v1" {
				t.Fatalf("sanitized annotations = %#v, want only teknoir.local/demo:v1", ann)
			}
		}
	}
	if !foundIndex {
		t.Fatal("sanitized tar missing index.json")
	}
}

func TestSanitizeOCITarRejectsAttacks(t *testing.T) {
	t.Run("docker manifest.json rejected", func(t *testing.T) {
		raw, _ := buildTestOCITar(t, nil, func(tw *tar.Writer) {
			body := []byte(`[{"RepoTags":["docker.io/rancher/coredns:1.14"]}]`)
			_ = tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: "manifest.json", Size: int64(len(body)), Mode: 0o644})
			_, _ = tw.Write(body)
		})
		if _, err := SanitizeOCITar(bytes.NewReader(raw), io.Discard, "teknoir.local/a:1", 10<<20); !errors.Is(err, ErrInvalidArchive) {
			t.Fatalf("err = %v, want ErrInvalidArchive", err)
		}
	})

	t.Run("symlink rejected", func(t *testing.T) {
		raw, _ := buildTestOCITar(t, nil, func(tw *tar.Writer) {
			_ = tw.WriteHeader(&tar.Header{Typeflag: tar.TypeSymlink, Name: "blobs/sha256/" + strings.Repeat("b", 64), Linkname: "/etc/passwd"})
		})
		if _, err := SanitizeOCITar(bytes.NewReader(raw), io.Discard, "teknoir.local/a:1", 10<<20); !errors.Is(err, ErrInvalidArchive) {
			t.Fatalf("err = %v, want ErrInvalidArchive", err)
		}
	})

	t.Run("path traversal rejected", func(t *testing.T) {
		raw, _ := buildTestOCITar(t, nil, func(tw *tar.Writer) {
			body := []byte("x")
			_ = tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: "../escape", Size: 1, Mode: 0o644})
			_, _ = tw.Write(body)
		})
		if _, err := SanitizeOCITar(bytes.NewReader(raw), io.Discard, "teknoir.local/a:1", 10<<20); !errors.Is(err, ErrInvalidArchive) {
			t.Fatalf("err = %v, want ErrInvalidArchive", err)
		}
	})

	t.Run("multiple manifests rejected", func(t *testing.T) {
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		blob := []byte(`{}`)
		sum := sha256.Sum256(blob)
		h := hex.EncodeToString(sum[:])
		d := digest.NewDigestFromEncoded(digest.SHA256, h)
		write := func(n string, b []byte) {
			_ = tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: n, Size: int64(len(b)), Mode: 0o644})
			_, _ = tw.Write(b)
		}
		write(ocispec.ImageLayoutFile, []byte(`{"imageLayoutVersion":"1.0.0"}`))
		write("blobs/sha256/"+h, blob)
		idxBytes, _ := json.Marshal(ocispec.Index{
			Versioned: specs.Versioned{SchemaVersion: 2},
			Manifests: []ocispec.Descriptor{
				{Digest: d, Size: 2},
				{Digest: d, Size: 2},
			},
		})
		write(ocispec.ImageIndexFile, idxBytes)
		_ = tw.Close()
		if _, err := SanitizeOCITar(bytes.NewReader(buf.Bytes()), io.Discard, "teknoir.local/a:1", 10<<20); !errors.Is(err, ErrInvalidArchive) {
			t.Fatalf("err = %v, want ErrInvalidArchive", err)
		}
	})

	t.Run("blob digest mismatch rejected", func(t *testing.T) {
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		badHex := strings.Repeat("0", 64)
		body := []byte("tampered")
		write := func(n string, b []byte) {
			_ = tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: n, Size: int64(len(b)), Mode: 0o644})
			_, _ = tw.Write(b)
		}
		write(ocispec.ImageLayoutFile, []byte(`{"imageLayoutVersion":"1.0.0"}`))
		write("blobs/sha256/"+badHex, body)
		_ = tw.Close()
		if _, err := SanitizeOCITar(bytes.NewReader(buf.Bytes()), io.Discard, "teknoir.local/a:1", 10<<20); !errors.Is(err, ErrInvalidArchive) {
			t.Fatalf("err = %v, want ErrInvalidArchive", err)
		}
	})

	t.Run("oversized archive rejected with ErrTooLarge", func(t *testing.T) {
		raw, _ := buildTestOCITar(t, nil)
		if _, err := SanitizeOCITar(bytes.NewReader(raw), io.Discard, "teknoir.local/a:1", int64(len(raw)-100)); !errors.Is(err, ErrTooLarge) {
			t.Fatalf("err = %v, want ErrTooLarge", err)
		}
	})
}

type fakeStore struct {
	mu           sync.Mutex
	images       map[string]ImageRecord
	healthyErr   error
	importBlock  chan struct{}
	importStart  chan struct{}
	importCalled int
}

func newFakeStore() *fakeStore {
	return &fakeStore{
		images: map[string]ImageRecord{
			// Pre-seed a system image to verify List never leaks it and quota ignores it.
			"docker.io/rancher/mirrored-coredns-coredns:1.14.3": {
				Name:   "docker.io/rancher/mirrored-coredns-coredns:1.14.3",
				Digest: "sha256:" + strings.Repeat("c", 64),
			},
		},
	}
}

func (f *fakeStore) Healthy(context.Context) error { return f.healthyErr }
func (f *fakeStore) Close() error                  { return nil }

func (f *fakeStore) List(context.Context) ([]ImageRecord, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]ImageRecord, 0, len(f.images))
	for _, r := range f.images {
		out = append(out, r)
	}
	return out, nil
}

func (f *fakeStore) Delete(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.images[name]; !ok {
		return ErrNotFound
	}
	delete(f.images, name)
	return nil
}

func (f *fakeStore) Import(ctx context.Context, targetName string, sanitizedTar io.Reader) (ImageRecord, error) {
	f.mu.Lock()
	f.importCalled++
	startCh := f.importStart
	blockCh := f.importBlock
	f.mu.Unlock()

	if startCh != nil {
		close(startCh)
	}
	if blockCh != nil {
		select {
		case <-blockCh:
		case <-ctx.Done():
			return ImageRecord{}, ctx.Err()
		}
	}

	// Drain sanitized tar and verify index.json carries only targetName.
	tr := tar.NewReader(sanitizedTar)
	var dgst string
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return ImageRecord{}, err
		}
		if hdr.Name == ocispec.ImageIndexFile {
			b, err := io.ReadAll(tr)
			if err != nil {
				return ImageRecord{}, err
			}
			var idx ocispec.Index
			if err := json.Unmarshal(b, &idx); err != nil {
				return ImageRecord{}, err
			}
			if len(idx.Manifests) != 1 || idx.Manifests[0].Annotations["io.containerd.image.name"] != targetName {
				return ImageRecord{}, errors.New("unsanitized index")
			}
			dgst = idx.Manifests[0].Digest.String()
		} else {
			if _, err := io.Copy(io.Discard, tr); err != nil {
				return ImageRecord{}, err
			}
		}
	}
	rec := ImageRecord{Name: targetName, Digest: dgst, CreatedAt: time.Now().UTC()}
	f.mu.Lock()
	f.images[targetName] = rec
	f.mu.Unlock()
	return rec, nil
}

func TestServerAllowlistQuotaAndLifecycle(t *testing.T) {
	fs := newFakeStore()
	srv, err := New(Config{
		Store:     fs,
		MaxBytes:  1 << 20,
		MaxImages: 2,
		Timeout:   10 * time.Second,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// Route allowlist checks.
	for _, tc := range []struct {
		method string
		target string
		want   int
	}{
		{http.MethodGet, "/healthz", http.StatusOK},
		{http.MethodPost, "/healthz", http.StatusMethodNotAllowed},
		{http.MethodGet, "/v1/import?name=teknoir.local/a:1", http.StatusMethodNotAllowed},
		{http.MethodGet, "/v2/", http.StatusNotFound},
		{http.MethodPut, "/v1/import/", http.StatusNotFound},
		{http.MethodPut, "/v1/..%2fv1/import?name=teknoir.local/a:1", http.StatusNotFound},
		{http.MethodDelete, "/v1/images?name=docker.io/rancher/mirrored-coredns-coredns:1.14.3", http.StatusBadRequest},
		{http.MethodPut, "/v1/import?name=docker.io/rancher/mirrored-coredns-coredns:1.14.3", http.StatusBadRequest},
	} {
		req := httptest.NewRequest(tc.method, tc.target, nil)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Errorf("%s %s -> %d, want %d (body=%s)", tc.method, tc.target, rec.Code, tc.want, rec.Body.String())
		}
	}
	if fs.importCalled != 0 {
		t.Fatalf("store.Import called %d times on rejected requests", fs.importCalled)
	}

	raw, wantDigest := buildTestOCITar(t, map[string]string{
		"io.containerd.image.name": "docker.io/rancher/klipper-helm:v0.9.0",
	})

	// Import two distinct images (hits MaxImages=2).
	for _, name := range []string{"teknoir.local/app1:v1", "teknoir.local/app2:v1"} {
		req := httptest.NewRequest(http.MethodPut, "/v1/import?name="+name, bytes.NewReader(raw))
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("PUT %s -> %d: %s", name, rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), wantDigest) {
			t.Errorf("PUT %s body = %s, want digest %s", name, rec.Body.String(), wantDigest)
		}
	}

	// Third distinct tag is rejected with 507, while overwriting an existing tag still succeeds.
	req := httptest.NewRequest(http.MethodPut, "/v1/import?name=teknoir.local/app3:v1", bytes.NewReader(raw))
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusInsufficientStorage {
		t.Fatalf("quota-exceeded PUT -> %d, want 507", rec.Code)
	}

	req = httptest.NewRequest(http.MethodPut, "/v1/import?name=teknoir.local/app1:v1", bytes.NewReader(raw))
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("overwrite PUT -> %d, want 200: %s", rec.Code, rec.Body.String())
	}

	// GET /v1/images returns only teknoir.local/* (never the pre-seeded rancher system image).
	req = httptest.NewRequest(http.MethodGet, "/v1/images", nil)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /v1/images -> %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "rancher") {
		t.Fatalf("GET /v1/images leaked system image: %s", rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "teknoir.local/app1:v1") || !strings.Contains(rec.Body.String(), "teknoir.local/app2:v1") {
		t.Fatalf("GET /v1/images missing imported images: %s", rec.Body.String())
	}

	// DELETE removes teknoir.local/app1:v1, second DELETE returns 404.
	req = httptest.NewRequest(http.MethodDelete, "/v1/images?name=teknoir.local/app1:v1", nil)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE app1 -> %d", rec.Code)
	}
	req = httptest.NewRequest(http.MethodDelete, "/v1/images?name=teknoir.local/app1:v1", nil)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("second DELETE app1 -> %d, want 404", rec.Code)
	}
}

func TestServerShutdownCancelsActiveImport(t *testing.T) {
	fs := newFakeStore()
	fs.importStart = make(chan struct{})
	fs.importBlock = make(chan struct{})

	srv, err := New(Config{Store: fs, Timeout: 30 * time.Second})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	serveDone := make(chan error, 1)
	go func() { serveDone <- srv.Serve(ln) }()

	raw, _ := buildTestOCITar(t, nil)
	reqDone := make(chan error, 1)
	go func() {
		req, _ := http.NewRequest(http.MethodPut, "http://"+ln.Addr().String()+"/v1/import?name=teknoir.local/slow:v1", bytes.NewReader(raw))
		resp, err := http.DefaultClient.Do(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		reqDone <- err
	}()

	select {
	case <-fs.importStart:
	case <-time.After(3 * time.Second):
		t.Fatal("import did not start in time")
	}

	start := time.Now()
	shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutCtx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("Shutdown took %v, expected prompt cancellation", elapsed)
	}
	<-serveDone
	<-reqDone
}

// writeRawTarBlock writes a standard 512-byte ustar header + padded payload directly so tests
// can emit authentic PAX 1.0 sparse headers (which Go's tar.Writer refuses to generate).
func writeRawTarBlock(buf *bytes.Buffer, name string, typeflag byte, payload []byte) {
	var hdr [512]byte
	copy(hdr[0:100], name)
	copy(hdr[100:108], "0000644\x00")
	copy(hdr[108:116], "0000000\x00")
	copy(hdr[116:124], "0000000\x00")
	octSize := fmtOctal(int64(len(payload)), 11)
	copy(hdr[124:136], octSize+"\x00")
	copy(hdr[136:148], "00000000000\x00")
	for i := 148; i < 156; i++ {
		hdr[i] = ' '
	}
	hdr[156] = typeflag
	copy(hdr[257:263], "ustar\x00")
	copy(hdr[263:265], "00")
	var sum int64
	for _, b := range hdr {
		sum += int64(b)
	}
	copy(hdr[148:156], fmtOctal(sum, 6)+"\x00 ")
	buf.Write(hdr[:])
	buf.Write(payload)
	if rem := len(payload) % 512; rem != 0 {
		buf.Write(make([]byte, 512-rem))
	}
}

func fmtOctal(v int64, width int) string {
	b := make([]byte, width)
	for i := width - 1; i >= 0; i-- {
		b[i] = byte('0' + (v & 7))
		v >>= 3
	}
	return string(b)
}

// buildPAXSparseTar constructs a tiny PAX 1.0 sparse tar whose raw size is ~3 KiB but whose
// logical expanded size is sparseSize bytes (e.g. 8 MiB of zeros).
func buildPAXSparseTar(t *testing.T, blobName string, sparseSize int64) []byte {
	t.Helper()
	var buf bytes.Buffer

	// Valid oci-layout first so we test the sparse blob entry itself.
	writeRawTarBlock(&buf, ocispec.ImageLayoutFile, tar.TypeReg, []byte(`{"imageLayoutVersion":"1.0.0"}`))

	paxKV := func(k, v string) string {
		rec := " " + k + "=" + v + "\n"
		l := len(rec) + 1
		for {
			s := fmtInt(l) + rec
			if len(s) == l {
				return s
			}
			l = len(s)
		}
	}
	paxData := paxKV("GNU.sparse.major", "1") +
		paxKV("GNU.sparse.minor", "0") +
		paxKV("GNU.sparse.name", blobName) +
		paxKV("GNU.sparse.realsize", fmtInt(int(sparseSize)))
	writeRawTarBlock(&buf, "PaxHeaders/sparse", tar.TypeXHeader, []byte(paxData))

	// PAX 1.0 sparse map (1 block of 512 bytes: "0\n" = 0 data extents, all hole).
	sparseMap := make([]byte, 512)
	copy(sparseMap, "0\n")
	writeRawTarBlock(&buf, "GNUSparseFile.0/blob", tar.TypeReg, sparseMap)

	// End-of-archive zero blocks.
	buf.Write(make([]byte, 1024))
	return buf.Bytes()
}

func fmtInt(v int) string {
	if v == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for v > 0 {
		i--
		b[i] = byte('0' + v%10)
		v /= 10
	}
	return string(b[i:])
}

func TestSanitizeOCITarRejectsSparseTar(t *testing.T) {
	// Raw tar is < 4 KiB, but logical expanded size is 8 MiB against a 1 MiB cap.
	const capBytes = 1 << 20
	const sparseBytes = 8 << 20
	blobName := "blobs/sha256/" + strings.Repeat("a", 64)
	raw := buildPAXSparseTar(t, blobName, sparseBytes)
	if int64(len(raw)) >= capBytes {
		t.Fatalf("expected compact sparse tar, got %d bytes", len(raw))
	}

	// Prove Go's archive/tar actually parses this archive as an 8 MiB sparse file (non-vacuous test).
	probeTR := tar.NewReader(bytes.NewReader(raw))
	if _, err := probeTR.Next(); err != nil {
		t.Fatalf("probe oci-layout: %v", err)
	}
	hdr, err := probeTR.Next()
	if err != nil {
		t.Fatalf("probe sparse entry: %v", err)
	}
	if hdr.Name != blobName || hdr.Size != sparseBytes {
		t.Fatalf("probe sparse header = (%q, %d), want (%q, %d)", hdr.Name, hdr.Size, blobName, sparseBytes)
	}

	var out bytes.Buffer
	_, err = SanitizeOCITar(bytes.NewReader(raw), &out, "teknoir.local/sparse:v1", capBytes)
	if err == nil {
		t.Fatalf("SanitizeOCITar accepted sparse tar (wrote %d bytes)", out.Len())
	}
	if !errors.Is(err, ErrInvalidArchive) && !errors.Is(err, ErrTooLarge) {
		t.Fatalf("err = %v, want ErrInvalidArchive or ErrTooLarge", err)
	}
	if int64(out.Len()) > capBytes {
		t.Fatalf("wrote %d bytes, exceeding cap %d", out.Len(), capBytes)
	}
}

func TestServerDelayedBuildDoesNotBurnImportTimeoutOrHoldLock(t *testing.T) {
	fs := newFakeStore()
	srv, err := New(Config{
		Store:            fs,
		MaxBytes:         1 << 20,
		MaxImages:        4,
		Timeout:          300 * time.Millisecond,
		BuildWaitTimeout: 5 * time.Second,
		IdleReadTimeout:  200 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer func() { _ = srv.Shutdown(context.Background()) }()
	go func() { _ = srv.Serve(ln) }()

	raw, _ := buildTestOCITar(t, nil)

	// Start a PUT whose headers arrive immediately, but whose first byte waits 500ms (> Timeout=300ms),
	// simulating a slow buildkit Dockerfile build before the OCI tar streams.
	pr, pw := io.Pipe()
	firstResp := make(chan int, 1)
	go func() {
		req, _ := http.NewRequest(http.MethodPut, "http://"+ln.Addr().String()+"/v1/import?name=teknoir.local/slowbuild:v1", pr)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			firstResp <- -1
			return
		}
		_ = resp.Body.Close()
		firstResp <- resp.StatusCode
	}()

	// Wait briefly so the slow PUT has definitely entered handleImport's pre-lock peek.
	time.Sleep(100 * time.Millisecond)

	// While the slow build is waiting for its first byte, another import must NOT be blocked on opMu.
	req2, _ := http.NewRequest(http.MethodPut, "http://"+ln.Addr().String()+"/v1/import?name=teknoir.local/fast:v1", bytes.NewReader(raw))
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatalf("concurrent fast import failed: %v", err)
	}
	_ = resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("concurrent fast import status = %d, want 200", resp2.StatusCode)
	}

	// Keep waiting past Timeout (300ms total > 500ms) before sending the slow build's OCI tar.
	time.Sleep(450 * time.Millisecond)
	_, _ = pw.Write(raw)
	_ = pw.Close()

	if code := <-firstResp; code != http.StatusOK {
		t.Fatalf("slow-build import status = %d, want 200 (build wait must not consume import timeout)", code)
	}
}

func TestServerStalledClientMidStreamFreesLock(t *testing.T) {
	fs := newFakeStore()
	srv, err := New(Config{
		Store:            fs,
		MaxBytes:         1 << 20,
		MaxImages:        4,
		Timeout:          2 * time.Second,
		BuildWaitTimeout: 5 * time.Second,
		IdleReadTimeout:  150 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer func() { _ = srv.Shutdown(context.Background()) }()
	go func() { _ = srv.Serve(ln) }()

	// Send 1 byte so handleImport acquires opMu, then stall forever.
	pr, pw := io.Pipe()
	stalledCode := make(chan int, 1)
	go func() {
		req, _ := http.NewRequest(http.MethodPut, "http://"+ln.Addr().String()+"/v1/import?name=teknoir.local/stall:v1", pr)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			stalledCode <- -1
			return
		}
		_ = resp.Body.Close()
		stalledCode <- resp.StatusCode
	}()
	_, _ = pw.Write([]byte("X"))

	select {
	case code := <-stalledCode:
		if code != http.StatusRequestTimeout && code != http.StatusBadRequest {
			t.Fatalf("stalled client status = %d, want 408 or 400", code)
		}
	case <-time.After(2 * time.Second):
		_ = pw.Close()
		t.Fatal("stalled client did not time out promptly")
	}
	_ = pw.Close()

	// Subsequent valid import must succeed immediately (opMu was released).
	raw, _ := buildTestOCITar(t, nil)
	req, _ := http.NewRequest(http.MethodPut, "http://"+ln.Addr().String()+"/v1/import?name=teknoir.local/afterstall:v1", bytes.NewReader(raw))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("post-stall import failed: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("post-stall import status = %d, want 200", resp.StatusCode)
	}
}
