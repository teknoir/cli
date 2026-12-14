package imgimport

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"strings"

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

const (
	// ImagePrefix is the only image reference prefix the importer accepts, lists, or deletes.
	// Using an unresolvable `.local` host with imagePullPolicy: Never guarantees kubelet can
	// never overwrite system tags (e.g. docker.io/rancher/*) or fall back to Docker Hub.
	ImagePrefix = "teknoir.local/"

	// ManagedByLabel marks every image record created by this importer in containerd.
	ManagedByLabel = "teknoir.org/managed-by"
	// ManagedByValue is the value of ManagedByLabel.
	ManagedByValue = "image-importer"

	maxOCILayoutBytes = 4 * 1024
	maxIndexJSONBytes = 1 * 1024 * 1024
)

var (
	// ErrInvalidImageName is returned when an image name falls outside teknoir.local/<app>:<tag>.
	ErrInvalidImageName = errors.New("invalid image name")
	// ErrTooLarge is returned when an uploaded archive exceeds the configured size limit.
	ErrTooLarge = errors.New("archive exceeds maximum size")
	// ErrInvalidArchive is returned when an uploaded tar is not a valid single-image OCI layout.
	ErrInvalidArchive = errors.New("invalid OCI image archive")

	imageNameRe = regexp.MustCompile(`^teknoir\.local/[a-z0-9](?:[a-z0-9._-]{0,61}[a-z0-9])?:[a-zA-Z0-9_][a-zA-Z0-9._-]{0,127}$`)
	blobPathRe  = regexp.MustCompile(`^blobs/sha256/[0-9a-f]{64}$`)
)

// ValidateImageName checks that name strictly matches teknoir.local/<app>:<tag> with no path
// traversal, digest suffix, or extra segments.
func ValidateImageName(name string) error {
	if !imageNameRe.MatchString(name) {
		return fmt.Errorf("%w: must match teknoir.local/<app>:<tag>", ErrInvalidImageName)
	}
	if strings.Contains(name, "..") {
		return fmt.Errorf("%w: must not contain '..'", ErrInvalidImageName)
	}
	return nil
}

// SanitizeOCITar validates a streaming OCI layout tar from src and writes a sanitized OCI layout
// tar to dst. It enforces:
//   - total raw tar bytes <= maxBytes (returns ErrTooLarge if exceeded);
//   - only regular files and directories (no symlinks, hardlinks, FIFOs, devices);
//   - only OCI layout paths: oci-layout, index.json (once), blobs[/sha256[/<64-hex>]];
//     Docker manifest.json / repositories and unexpected paths are rejected;
//   - oci-layout declares imageLayoutVersion 1.0.0;
//   - index.json contains exactly one manifest descriptor, with all incoming annotations
//     (including io.containerd.image.name and org.opencontainers.image.ref.name) stripped and
//     replaced with only io.containerd.image.name = targetName.
//
// Returns the total compressed/raw bytes read from src.
func SanitizeOCITar(src io.Reader, dst io.Writer, targetName string, maxBytes int64) (int64, error) {
	if err := ValidateImageName(targetName); err != nil {
		return 0, err
	}
	if maxBytes <= 0 {
		return 0, fmt.Errorf("%w: invalid size limit", ErrInvalidArchive)
	}

	cr := &countingLimitReader{r: src, limit: maxBytes}
	tr := tar.NewReader(cr)
	tw := tar.NewWriter(dst)

	var (
		seenLayout   bool
		seenIndex    bool
		seenBlobs    = make(map[string]struct{})
		blobCount    int
		logicalBytes int64
	)

	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			if cr.exceeded {
				return cr.n, ErrTooLarge
			}
			return cr.n, fmt.Errorf("%w: read tar header: %v", ErrInvalidArchive, err)
		}

		// Clean and strictly validate path before trusting anything in the header.
		rawName := hdr.Name
		if strings.HasPrefix(rawName, "/") || strings.Contains(rawName, "\\") || strings.Contains(rawName, "..") {
			return cr.n, fmt.Errorf("%w: disallowed path %q", ErrInvalidArchive, rawName)
		}
		clean := path.Clean(rawName)
		if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || strings.HasPrefix(clean, "/") {
			if hdr.Typeflag == tar.TypeDir && (clean == "." || rawName == "./") {
				continue
			}
			return cr.n, fmt.Errorf("%w: disallowed path %q", ErrInvalidArchive, rawName)
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			if clean != "blobs" && clean != "blobs/sha256" {
				return cr.n, fmt.Errorf("%w: disallowed directory %q", ErrInvalidArchive, clean)
			}
			outHdr := &tar.Header{
				Typeflag: tar.TypeDir,
				Name:     clean + "/",
				Mode:     0o755,
			}
			if err := tw.WriteHeader(outHdr); err != nil {
				return cr.n, err
			}
			continue
		case tar.TypeReg:
			if hdr.Size < 0 {
				return cr.n, fmt.Errorf("%w: negative size for %q", ErrInvalidArchive, clean)
			}
			// Reject PAX sparse entries: archive/tar transparently expands sparse holes, which
			// would otherwise let a tiny sparse tar bypass the raw byte limit.
			for k := range hdr.PAXRecords {
				if strings.HasPrefix(k, "GNU.sparse.") {
					return cr.n, fmt.Errorf("%w: sparse tar entry disallowed for %q", ErrInvalidArchive, clean)
				}
			}
			if hdr.Size > maxBytes-logicalBytes {
				return cr.n, ErrTooLarge
			}
			logicalBytes += hdr.Size
		default:
			return cr.n, fmt.Errorf("%w: unsupported tar entry type %d for %q", ErrInvalidArchive, hdr.Typeflag, clean)
		}

		switch {
		case clean == ocispec.ImageLayoutFile:
			if seenLayout {
				return cr.n, fmt.Errorf("%w: duplicate %s", ErrInvalidArchive, ocispec.ImageLayoutFile)
			}
			if hdr.Size > maxOCILayoutBytes {
				return cr.n, fmt.Errorf("%w: %s too large", ErrInvalidArchive, ocispec.ImageLayoutFile)
			}
			data, err := readExact(tr, hdr.Size, cr)
			if err != nil {
				return cr.n, err
			}
			var layout ocispec.ImageLayout
			if err := json.Unmarshal(data, &layout); err != nil {
				return cr.n, fmt.Errorf("%w: parse %s: %v", ErrInvalidArchive, ocispec.ImageLayoutFile, err)
			}
			if layout.Version != ocispec.ImageLayoutVersion {
				return cr.n, fmt.Errorf("%w: unsupported imageLayoutVersion %q", ErrInvalidArchive, layout.Version)
			}
			canonical, _ := json.Marshal(ocispec.ImageLayout{Version: ocispec.ImageLayoutVersion})
			if err := writeRegFile(tw, ocispec.ImageLayoutFile, canonical); err != nil {
				return cr.n, err
			}
			seenLayout = true

		case clean == ocispec.ImageIndexFile:
			if seenIndex {
				return cr.n, fmt.Errorf("%w: duplicate %s", ErrInvalidArchive, ocispec.ImageIndexFile)
			}
			if hdr.Size > maxIndexJSONBytes {
				return cr.n, fmt.Errorf("%w: %s too large", ErrInvalidArchive, ocispec.ImageIndexFile)
			}
			data, err := readExact(tr, hdr.Size, cr)
			if err != nil {
				return cr.n, err
			}
			var idx ocispec.Index
			if err := json.Unmarshal(data, &idx); err != nil {
				return cr.n, fmt.Errorf("%w: parse %s: %v", ErrInvalidArchive, ocispec.ImageIndexFile, err)
			}
			if len(idx.Manifests) != 1 {
				return cr.n, fmt.Errorf("%w: %s must contain exactly 1 manifest descriptor, got %d", ErrInvalidArchive, ocispec.ImageIndexFile, len(idx.Manifests))
			}
			desc := idx.Manifests[0]
			if err := desc.Digest.Validate(); err != nil {
				return cr.n, fmt.Errorf("%w: invalid manifest digest: %v", ErrInvalidArchive, err)
			}
			// Strip every incoming annotation (including io.containerd.image.name and
			// org.opencontainers.image.ref.name) and pin only the validated targetName.
			desc.Annotations = map[string]string{
				"io.containerd.image.name": targetName,
			}
			sanitizedIdx := ocispec.Index{
				Versioned: idx.Versioned,
				MediaType: idx.MediaType,
				Manifests: []ocispec.Descriptor{desc},
			}
			if sanitizedIdx.SchemaVersion == 0 {
				sanitizedIdx.SchemaVersion = 2
			}
			canonical, err := json.Marshal(sanitizedIdx)
			if err != nil {
				return cr.n, err
			}
			if err := writeRegFile(tw, ocispec.ImageIndexFile, canonical); err != nil {
				return cr.n, err
			}
			seenIndex = true

		case blobPathRe.MatchString(clean):
			if _, dup := seenBlobs[clean]; dup {
				return cr.n, fmt.Errorf("%w: duplicate blob %q", ErrInvalidArchive, clean)
			}
			seenBlobs[clean] = struct{}{}
			blobCount++
			outHdr := &tar.Header{
				Typeflag: tar.TypeReg,
				Name:     clean,
				Size:     hdr.Size,
				Mode:     0o644,
			}
			if err := tw.WriteHeader(outHdr); err != nil {
				return cr.n, err
			}
			h := sha256.New()
			if _, err := io.CopyN(io.MultiWriter(tw, h), tr, hdr.Size); err != nil {
				if cr.exceeded {
					return cr.n, ErrTooLarge
				}
				return cr.n, fmt.Errorf("%w: copy blob %q: %v", ErrInvalidArchive, clean, err)
			}
			wantHex := strings.TrimPrefix(clean, "blobs/sha256/")
			if gotHex := hex.EncodeToString(h.Sum(nil)); gotHex != wantHex {
				return cr.n, fmt.Errorf("%w: digest mismatch for %q", ErrInvalidArchive, clean)
			}

		default:
			return cr.n, fmt.Errorf("%w: disallowed archive entry %q", ErrInvalidArchive, clean)
		}
	}

	// Drain any trailing bytes (tar end-of-archive zero blocks) so we catch oversized trailers.
	if _, err := io.Copy(io.Discard, cr); err != nil {
		return cr.n, err
	}
	if cr.exceeded {
		return cr.n, ErrTooLarge
	}

	if !seenLayout {
		return cr.n, fmt.Errorf("%w: missing %s", ErrInvalidArchive, ocispec.ImageLayoutFile)
	}
	if !seenIndex {
		return cr.n, fmt.Errorf("%w: missing %s", ErrInvalidArchive, ocispec.ImageIndexFile)
	}
	if blobCount == 0 {
		return cr.n, fmt.Errorf("%w: archive contains no blobs", ErrInvalidArchive)
	}
	if err := tw.Close(); err != nil {
		return cr.n, err
	}
	return cr.n, nil
}

func readExact(r io.Reader, size int64, cr *countingLimitReader) ([]byte, error) {
	var buf bytes.Buffer
	buf.Grow(int(size))
	if _, err := io.CopyN(&buf, r, size); err != nil {
		if cr.exceeded {
			return nil, ErrTooLarge
		}
		return nil, fmt.Errorf("%w: short read: %v", ErrInvalidArchive, err)
	}
	return buf.Bytes(), nil
}

func writeRegFile(tw *tar.Writer, name string, data []byte) error {
	hdr := &tar.Header{
		Typeflag: tar.TypeReg,
		Name:     name,
		Size:     int64(len(data)),
		Mode:     0o644,
	}
	if err := tw.WriteHeader(hdr); err != nil {
		return err
	}
	_, err := tw.Write(data)
	return err
}

type countingLimitReader struct {
	r        io.Reader
	limit    int64
	n        int64
	exceeded bool
}

func (c *countingLimitReader) Read(p []byte) (int, error) {
	if c.exceeded {
		return 0, ErrTooLarge
	}
	remain := c.limit - c.n + 1
	if int64(len(p)) > remain {
		p = p[:remain]
	}
	n, err := c.r.Read(p)
	c.n += int64(n)
	if c.n > c.limit {
		c.exceeded = true
		return 0, ErrTooLarge
	}
	return n, err
}
