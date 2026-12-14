//go:build linux

package imgimport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/containerd/v2/core/images/archive"
	"github.com/containerd/containerd/v2/core/leases"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/errdefs"
	"github.com/containerd/platforms"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

// maxMetadataBlobBytes caps OCI index, manifest, and config JSON blobs read into memory so a
// crafted multi-hundred-megabyte "manifest" blob cannot OOM-kill the 256Mi importer container.
const maxMetadataBlobBytes int64 = 4 << 20

// ContainerdStore talks to k3s's containerd over its Unix domain socket and only reads,
// writes, or deletes image records whose Name starts with teknoir.local/.
type ContainerdStore struct {
	c         *client.Client
	namespace string
	platform  platforms.MatchComparer
}

// OpenContainerd connects to containerd at socketPath using namespace (default "k8s.io").
func OpenContainerd(socketPath, namespace string) (Store, error) {
	if strings.TrimSpace(socketPath) == "" {
		return nil, errors.New("containerd socket path is required")
	}
	if strings.TrimSpace(namespace) == "" {
		namespace = "k8s.io"
	}
	plat := platforms.DefaultStrict()
	c, err := client.New(
		socketPath,
		client.WithDefaultNamespace(namespace),
		client.WithDefaultPlatform(plat),
	)
	if err != nil {
		return nil, fmt.Errorf("connect containerd %s: %w", socketPath, err)
	}
	return &ContainerdStore{
		c:         c,
		namespace: namespace,
		platform:  plat,
	}, nil
}

func (s *ContainerdStore) nsCtx(ctx context.Context) context.Context {
	return namespaces.WithNamespace(ctx, s.namespace)
}

func (s *ContainerdStore) Close() error {
	return s.c.Close()
}

func (s *ContainerdStore) Healthy(ctx context.Context) error {
	ok, err := s.c.IsServing(s.nsCtx(ctx))
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("containerd not serving")
	}
	return nil
}

func (s *ContainerdStore) List(ctx context.Context) ([]ImageRecord, error) {
	ctx = s.nsCtx(ctx)
	all, err := s.c.ImageService().List(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]ImageRecord, 0)
	for _, img := range all {
		if !strings.HasPrefix(img.Name, ImagePrefix) {
			continue
		}
		out = append(out, ImageRecord{
			Name:      img.Name,
			Digest:    img.Target.Digest.String(),
			CreatedAt: img.CreatedAt,
		})
	}
	return out, nil
}

func (s *ContainerdStore) Delete(ctx context.Context, targetName string) error {
	if err := ValidateImageName(targetName); err != nil {
		return err
	}
	ctx = s.nsCtx(ctx)
	err := s.c.ImageService().Delete(ctx, targetName, images.SynchronousDelete())
	if err != nil {
		if errdefs.IsNotFound(err) {
			return ErrNotFound
		}
		return err
	}
	return nil
}

// Import ingests a sanitized single-image OCI archive, pins its child blobs for containerd GC,
// unpacks it for the host platform, and only then records the single image name targetName in
// ImageService. It never reads image names from archive annotations, so system tags in k8s.io
// cannot be overwritten even by a crafted archive.
func (s *ContainerdStore) Import(ctx context.Context, targetName string, sanitizedTar io.Reader) (ImageRecord, error) {
	if err := ValidateImageName(targetName); err != nil {
		return ImageRecord{}, err
	}
	ctx = s.nsCtx(ctx)
	// Bound lease expiration tightly to the import deadline so even an OOM kill mid-import never
	// pins blobs on disk for containerd's 24h default lease TTL.
	leaseTTL := DefaultTimeout + 2*time.Minute
	if dl, ok := ctx.Deadline(); ok {
		if rem := time.Until(dl) + 2*time.Minute; rem > 0 {
			leaseTTL = rem
		}
	}
	ctx, done, err := s.c.WithLease(ctx, leases.WithRandomID(), leases.WithExpiration(leaseTTL))
	if err != nil {
		return ImageRecord{}, fmt.Errorf("acquire containerd lease: %w", err)
	}
	defer func() { _ = done(s.nsCtx(context.Background())) }()

	cs := s.c.ContentStore()
	idxDesc, err := archive.ImportIndex(ctx, cs, sanitizedTar)
	if err != nil {
		return ImageRecord{}, fmt.Errorf("ingest OCI archive: %w", err)
	}
	if err := checkMetadataBlobSize(ctx, cs, idxDesc); err != nil {
		return ImageRecord{}, fmt.Errorf("index.json: %w", err)
	}

	rawIdx, err := content.ReadBlob(ctx, cs, idxDesc)
	if err != nil {
		return ImageRecord{}, fmt.Errorf("read index.json blob: %w", err)
	}
	var idx ocispec.Index
	if err := json.Unmarshal(rawIdx, &idx); err != nil {
		return ImageRecord{}, fmt.Errorf("decode index.json: %w", err)
	}
	if len(idx.Manifests) != 1 {
		return ImageRecord{}, fmt.Errorf("expected 1 manifest in index.json, got %d", len(idx.Manifests))
	}
	target := idx.Manifests[0]
	// Strip any annotations on the stored descriptor; the image record Name is solely targetName.
	target.Annotations = nil

	// Guard target and every index, manifest, and config blob against oversized allocations
	// before walking or unpacking, while pinning child blobs for containerd GC.
	if err := checkMetadataBlobSize(ctx, cs, target); err != nil {
		return ImageRecord{}, fmt.Errorf("target manifest: %w", err)
	}
	baseChildren := images.ChildrenHandler(cs)
	guardedChildren := images.HandlerFunc(func(ctx context.Context, desc ocispec.Descriptor) ([]ocispec.Descriptor, error) {
		if !images.IsLayerType(desc.MediaType) {
			if err := checkMetadataBlobSize(ctx, cs, desc); err != nil {
				return nil, err
			}
		}
		children, err := baseChildren(ctx, desc)
		if err != nil {
			return nil, err
		}
		if images.IsManifestType(desc.MediaType) && len(children) > 0 {
			// children[0] of a manifest is always its config descriptor; check size unconditionally
			// even if an attacker labels it with a layer mediaType.
			if err := checkMetadataBlobSize(ctx, cs, children[0]); err != nil {
				return nil, fmt.Errorf("image config: %w", err)
			}
		}
		return children, nil
	})
	walkHandler := images.SetChildrenLabels(
		cs,
		images.FilterPlatforms(guardedChildren, s.platform),
	)
	if err := images.WalkNotEmpty(ctx, walkHandler, target); err != nil {
		return ImageRecord{}, fmt.Errorf("pin image blobs: %w", err)
	}

	candidate := images.Image{
		Name:   targetName,
		Target: target,
		Labels: map[string]string{
			ManagedByLabel: ManagedByValue,
		},
	}

	// Unpack BEFORE updating/creating the image record so a corrupt layer or incompatible
	// platform never creates or overwrites a tag in k8s.io.
	if err := client.NewImageWithPlatform(s.c, candidate, s.platform).Unpack(ctx, ""); err != nil {
		return ImageRecord{}, fmt.Errorf("unpack %s: %w", targetName, err)
	}

	is := s.c.ImageService()
	saved, err := is.Update(ctx, candidate, "target", "labels")
	if err != nil {
		if !errdefs.IsNotFound(err) {
			return ImageRecord{}, fmt.Errorf("update image %s: %w", targetName, err)
		}
		saved, err = is.Create(ctx, candidate)
		if err != nil {
			return ImageRecord{}, fmt.Errorf("create image %s: %w", targetName, err)
		}
	}

	return ImageRecord{
		Name:      saved.Name,
		Digest:    saved.Target.Digest.String(),
		CreatedAt: saved.CreatedAt,
	}, nil
}

func checkMetadataBlobSize(ctx context.Context, cs content.Store, desc ocispec.Descriptor) error {
	if desc.Size > maxMetadataBlobBytes {
		return fmt.Errorf("metadata blob %s exceeds %d bytes (%d)", desc.Digest, maxMetadataBlobBytes, desc.Size)
	}
	if len(desc.Data) > int(maxMetadataBlobBytes) {
		return fmt.Errorf("inline metadata blob %s exceeds %d bytes", desc.Digest, maxMetadataBlobBytes)
	}
	info, err := cs.Info(ctx, desc.Digest)
	if err != nil {
		return fmt.Errorf("stat metadata blob %s: %w", desc.Digest, err)
	}
	if info.Size > maxMetadataBlobBytes {
		return fmt.Errorf("metadata blob %s exceeds %d bytes (%d)", desc.Digest, maxMetadataBlobBytes, info.Size)
	}
	return nil
}
