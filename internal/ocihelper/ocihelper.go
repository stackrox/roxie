package ocihelper

import (
	"archive/tar"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/daemon"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	mobyclient "github.com/moby/moby/client"

	log "github.com/stackrox/roxie/internal/logger"
)

// daemonProbeTimeout bounds the local daemon lookup so an unresponsive
// Docker/Podman socket doesn't block callers that have other fallbacks.
const daemonProbeTimeout = 5 * time.Second

// ImageExistsInDaemon reports whether the image is available in the local
// container runtime (Docker/Podman) reachable via containerRuntimeSocket.
func ImageExistsInDaemon(ctx context.Context, imageRef, containerRuntimeSocket string) (bool, error) {
	ref, err := name.ParseReference(imageRef)
	if err != nil {
		return false, fmt.Errorf("parsing image reference %q: %w", imageRef, err)
	}

	ctx, cancel := context.WithTimeout(ctx, daemonProbeTimeout)
	defer cancel()

	img, err := lookupImageFromDaemon(ctx, ref, containerRuntimeSocket)
	if err != nil {
		return false, err
	}
	return img != nil, nil
}

func lookupImageFromDaemon(ctx context.Context, ref name.Reference, containerRuntimeSocket string) (v1.Image, error) {
	daemonOpts := []daemon.Option{daemon.WithContext(ctx)}
	if containerRuntimeSocket != "" {
		client, err := mobyclient.New(mobyclient.WithHost(containerRuntimeSocket))
		if err != nil {
			return nil, fmt.Errorf("connecting to local daemon: %w", err)
		}
		defer client.Close()
		daemonOpts = append(daemonOpts, daemon.WithClient(client))
	}

	img, err := daemon.Image(ref, daemonOpts...)
	if cerrdefs.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("inspecting image %s: %w", ref, err)
	}
	return img, nil
}

// VerifyImageExistence verifies that an OCI image is accessible.
// Authentication is handled automatically from ~/.docker/config.json or $REGISTRY_AUTH_FILE.
func VerifyImageExistence(ctx context.Context, imageRef string) error {
	log.Dimf("Inspecting image %s", imageRef)

	ref, err := name.ParseReference(imageRef)
	if err != nil {
		return fmt.Errorf("invalid image reference: %w", err)
	}

	_, err = remote.Head(ref,
		remote.WithContext(ctx),
		remote.WithAuthFromKeychain(Keychain),
		remote.WithRetryStatusCodes(http.StatusTooManyRequests, http.StatusServiceUnavailable))
	if err != nil {
		return fmt.Errorf("image inspection failed: %w", err)
	}

	log.Dim("✓ Image is accessible")
	return nil
}

// ExtractManifestsFromImage extracts the /manifests/ directory from an operator bundle image.
// Authentication is handled automatically from ~/.docker/config.json or $REGISTRY_AUTH_FILE.
func ExtractManifestsFromImage(ctx context.Context, imageRef, destDir, containerRuntimeSocket string) error {
	tempDir, err := os.MkdirTemp("", "oci-image-")
	if err != nil {
		return fmt.Errorf("failed to create temp dir: %w", err)
	}
	defer os.RemoveAll(tempDir)

	log.Dimf("Using temporary directory: %s", tempDir)

	img, err := assureImageExistsLocally(ctx, imageRef, containerRuntimeSocket)
	if err != nil {
		return err
	}

	log.Dim("Extracting /manifests/ directory from image layers...")
	if err := extractManifestsFromImage(img, tempDir, destDir); err != nil {
		return err
	}

	log.Dimf("✓ Manifests extracted to: %s", destDir)
	return nil
}

func assureImageExistsLocally(ctx context.Context, imageRef, containerRuntimeSocket string) (v1.Image, error) {
	log.Dimf("Fetching image %s", imageRef)

	ref, err := name.ParseReference(imageRef)
	if err != nil {
		return nil, fmt.Errorf("invalid image reference: %w", err)
	}

	img, err := lookupImageFromDaemon(ctx, ref, containerRuntimeSocket)
	if img != nil {
		log.Dimf("✓ Image %s found in local daemon", imageRef)
		return img, nil
	}

	if err != nil {
		log.Dimf("Could not check local daemon, pulling from registry: %v", err)
	} else {
		log.Dim("Image not found in local daemon, pulling from registry")
	}

	// For operator bundles, we fetch linux/amd64 by default as they contain
	// platform-agnostic YAML files.
	platform := v1.Platform{
		OS:           "linux",
		Architecture: "amd64",
	}

	img, err = remote.Image(ref,
		remote.WithContext(ctx),
		remote.WithAuthFromKeychain(Keychain),
		remote.WithPlatform(platform))
	if err != nil {
		return nil, fmt.Errorf("failed to fetch image: %w", err)
	}

	log.Dim("✓ Image fetched successfully")
	return img, nil
}

// extractManifestsFromImage extracts /manifests/ from an OCI image.
func extractManifestsFromImage(img v1.Image, tempExtractDir, destDir string) error {
	layers, err := img.Layers()
	if err != nil {
		return fmt.Errorf("failed to get image layers: %w", err)
	}

	log.Dimf("Found %d layer(s) in image", len(layers))

	// Extract all layers into tempExtractDir
	for i, layer := range layers {
		log.Dimf("Extracting layer %d/%d...", i+1, len(layers))
		if err := extractLayerToDir(layer, tempExtractDir); err != nil {
			return fmt.Errorf("failed to extract layer %d: %w", i+1, err)
		}
	}

	// From the directory into which all layers have been extracted, copy the
	// /manifests/ directory to the destination.
	log.Dim("Copying manifests to destination...")
	manifestsDir := filepath.Join(tempExtractDir, "manifests")
	if _, err := os.Stat(manifestsDir); err != nil {
		return fmt.Errorf("no /manifests directory found in image: %w", err)
	}

	return os.CopyFS(destDir, os.DirFS(manifestsDir))
}

// extractLayerToDir extracts a single image layer to a directory.
func extractLayerToDir(layer v1.Layer, destDir string) error {
	rc, err := layer.Uncompressed()
	if err != nil {
		return fmt.Errorf("failed to get layer contents: %w", err)
	}
	defer rc.Close()

	return extractTarToDir(rc, destDir)
}

// extractTarToDir extracts an uncompressed tar stream to a directory.
func extractTarToDir(r io.Reader, destDir string) error {
	// Open a Root directory to prevent path traversal attacks.
	root, err := os.OpenRoot(destDir)
	if err != nil {
		return fmt.Errorf("failed to open directory %q as root directory: %w", destDir, err)
	}
	defer root.Close()

	tr := tar.NewReader(r)

	for {
		header, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("failed to read tar header: %w", err)
		}

		entryName := header.Name

		switch header.Typeflag {
		case tar.TypeDir:
			err := root.MkdirAll(entryName, 0755)
			if err != nil {
				return err
			}
		case tar.TypeReg:
			outFile, err := root.OpenFile(entryName, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, os.FileMode(header.Mode)&os.ModePerm)
			if err != nil {
				return fmt.Errorf("failed to create file %s: %w", entryName, err)
			}

			if _, err := io.Copy(outFile, tr); err != nil {
				outFile.Close()
				return fmt.Errorf("failed to write file %s: %w", entryName, err)
			}
			outFile.Close()
		default:
			log.Dimf("Skipping unsupported tar entry %s of type %c", entryName, header.Typeflag)
			continue
		}
	}

	return nil
}
