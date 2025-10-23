package pkg

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/criteo/command-launcher/internal/command"
	"github.com/criteo/command-launcher/internal/config"
	"github.com/criteo/command-launcher/internal/console"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	log "github.com/sirupsen/logrus"
	"github.com/spf13/viper"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/content/file"
)

type ociPackage struct {
	defaultPackage
	// Reference to the OCI artifact (e.g., "registry.example.com/repo/artifact:tag")
	Reference string
	// Digest of the manifest (for verification)
	ManifestDigest string
	// Temporary directory where artifact was downloaded
	TempDir string
}

// CreateOCIPackage creates a package from a downloaded OCI artifact
// The artifactDir should contain the extracted layers from the OCI artifact
func CreateOCIPackage(artifactDir string, reference string, manifestDigest string) (command.Package, error) {
	// Look for manifest.mf in the artifact directory
	manifestPath := filepath.Join(artifactDir, "manifest.mf")
	manifestFile, err := os.Open(manifestPath)
	if err != nil {
		return nil, fmt.Errorf("failed to open manifest.mf in OCI artifact: %s", err)
	}
	defer manifestFile.Close()

	mf, err := ReadManifest(manifestFile)
	if err != nil {
		return nil, fmt.Errorf("failed to read the manifest from OCI artifact: %s", err)
	}

	var pkg = ociPackage{
		defaultPackage: defaultPackage{
			Manifest: mf,
		},
		Reference:      reference,
		ManifestDigest: manifestDigest,
		TempDir:        artifactDir,
	}

	return &pkg, nil
}

// CreateOCIPackageFromRegistry downloads an OCI artifact from a registry and creates a package
func CreateOCIPackageFromRegistry(ctx context.Context, reference string, target oras.Target) (command.Package, error) {
	// Create temporary directory for artifact extraction
	tempDir, err := os.MkdirTemp("", "oci-artifact-*")
	if err != nil {
		return nil, fmt.Errorf("failed to create temp directory: %v", err)
	}

	// Create a file store for downloading
	fileStore, err := file.New(tempDir)
	if err != nil {
		os.RemoveAll(tempDir)
		return nil, fmt.Errorf("failed to create file store: %v", err)
	}
	defer fileStore.Close()

	// Parse reference to get tag/digest
	log.Infof("Downloading OCI artifact: %s", reference)

	// Copy (download) artifact from remote registry to local file store
	descriptor, err := oras.Copy(ctx, target, reference, fileStore, reference, oras.DefaultCopyOptions)
	if err != nil {
		os.RemoveAll(tempDir)
		return nil, fmt.Errorf("failed to download OCI artifact: %v", err)
	}

	manifestDigest := descriptor.Digest.String()
	log.Infof("Downloaded OCI artifact with digest: %s", manifestDigest)

	// Extract layers from the file store to a usable directory structure
	extractDir := filepath.Join(tempDir, "extracted")
	if err := os.MkdirAll(extractDir, 0755); err != nil {
		os.RemoveAll(tempDir)
		return nil, fmt.Errorf("failed to create extraction directory: %v", err)
	}

	// Read the manifest to get layer information
	manifestBytes, err := fileStore.Fetch(ctx, descriptor)
	if err != nil {
		os.RemoveAll(tempDir)
		return nil, fmt.Errorf("failed to fetch manifest: %v", err)
	}

	// Parse manifest to get layers
	var manifest ocispec.Manifest
	if err := parseJSON(manifestBytes, &manifest); err != nil {
		os.RemoveAll(tempDir)
		return nil, fmt.Errorf("failed to parse manifest: %v", err)
	}

	// Extract each layer
	for _, layer := range manifest.Layers {
		layerReader, err := fileStore.Fetch(ctx, layer)
		if err != nil {
			os.RemoveAll(tempDir)
			return nil, fmt.Errorf("failed to fetch layer %s: %v", layer.Digest, err)
		}

		// Extract layer based on media type
		if err := extractLayer(layerReader, extractDir, layer); err != nil {
			os.RemoveAll(tempDir)
			return nil, fmt.Errorf("failed to extract layer %s: %v", layer.Digest, err)
		}
	}

	// Create the package from the extracted directory
	pkg, err := CreateOCIPackage(extractDir, reference, manifestDigest)
	if err != nil {
		os.RemoveAll(tempDir)
		return nil, err
	}

	// Set the temp directory on the package for later cleanup
	if ociPkg, ok := pkg.(*ociPackage); ok {
		ociPkg.TempDir = tempDir
	}

	return pkg, nil
}

// InstallTo installs the OCI package to the target directory
func (pkg *ociPackage) InstallTo(targetDir string) (command.PackageManifest, error) {
	// Backup existing directory if it exists
	backupDir, err := pkg.createBackup(targetDir)
	if err != nil {
		return nil, err
	}

	// Install the package by copying from temp directory
	err = pkg.installFromDirectory(targetDir)
	if err != nil {
		// Restore backup on failure
		pkg.restoreBackup(backupDir, targetDir)
		return nil, err
	}

	// Clean up backup on success
	if backupDir != "" {
		os.RemoveAll(backupDir)
	}

	// Clean up temporary directory
	if pkg.TempDir != "" {
		os.RemoveAll(pkg.TempDir)
		pkg.TempDir = ""
	}

	return pkg.Manifest, nil
}

func (pkg *ociPackage) createBackup(targetDir string) (string, error) {
	// If target directory doesn't exist, no backup needed
	if _, err := os.Stat(targetDir); os.IsNotExist(err) {
		return "", nil
	}

	tmpDir, err := os.MkdirTemp("", "package-backup-*")
	if err != nil {
		return "", fmt.Errorf("cannot create temporary backup directory: %v", err)
	}

	backupDir := filepath.Join(tmpDir, pkg.Name())

	// Create backup directory and copy existing target directory contents
	if err := os.CopyFS(backupDir, os.DirFS(targetDir)); err != nil {
		os.RemoveAll(tmpDir)
		return "", fmt.Errorf("cannot backup existing package directory %s: %v", targetDir, err)
	}

	if err := os.RemoveAll(targetDir); err != nil {
		os.RemoveAll(tmpDir)
		return "", fmt.Errorf("cannot remove existing package directory %s: %v", targetDir, err)
	}

	return tmpDir, nil
}

func (pkg *ociPackage) installFromDirectory(targetDir string) error {
	// The artifact has been extracted to a temporary directory
	// Find the extracted directory
	extractedDir := filepath.Join(pkg.TempDir, "extracted")
	if _, err := os.Stat(extractedDir); os.IsNotExist(err) {
		// If extracted directory doesn't exist, use TempDir directly
		extractedDir = pkg.TempDir
	}

	// Create target directory
	if err := os.MkdirAll(targetDir, os.ModePerm); err != nil {
		return fmt.Errorf("cannot create target package directory %s: %v", targetDir, err)
	}

	// Copy all files from extracted directory to target
	if err := copyFolder(extractedDir, targetDir); err != nil {
		return fmt.Errorf("failed to copy OCI artifact contents: %v", err)
	}

	// Run setup hook if enabled
	if viper.GetBool(config.ENABLE_PACKAGE_SETUP_HOOK_KEY) {
		if err := pkg.RunSetup(targetDir); err != nil {
			return err
		}
	}

	return nil
}

func (pkg *ociPackage) restoreBackup(backupDir, targetDir string) {
	if backupDir == "" {
		return
	}

	// Remove failed installation
	if err := os.RemoveAll(targetDir); err != nil {
		console.Error("Failed to remove target directory %s: %v", targetDir, err)
		return
	}

	// Restore from backup
	packageBackupDir := filepath.Join(backupDir, pkg.Name())
	if err := os.CopyFS(targetDir, os.DirFS(packageBackupDir)); err != nil {
		console.Error("Failed to restore backup from %s to %s: %v", packageBackupDir, targetDir, err)
		return
	}

	// Clean up backup directory
	if err := os.RemoveAll(backupDir); err != nil {
		console.Warn("Failed to remove backup directory %s: %v", backupDir, err)
	} else {
		console.Warn("Restored the previous version of the package %s from backup", pkg.Name())
	}
}

// VerifyChecksum verifies the OCI artifact's manifest digest
func (pkg *ociPackage) VerifyChecksum(checksum string) (bool, error) {
	// For OCI artifacts, we verify the manifest digest
	if pkg.ManifestDigest == "" {
		return false, fmt.Errorf("no manifest digest available for OCI package %s@%s", pkg.Name(), pkg.Version())
	}

	// The checksum should match the manifest digest (without the algorithm prefix)
	// Manifest digest format: "sha256:abc123..."
	// Expected checksum format: "abc123..."
	digestWithoutAlgo := pkg.ManifestDigest
	if len(digestWithoutAlgo) > 7 && digestWithoutAlgo[:7] == "sha256:" {
		digestWithoutAlgo = digestWithoutAlgo[7:]
	}

	if digestWithoutAlgo != checksum && pkg.ManifestDigest != checksum {
		return false, fmt.Errorf("OCI package %s@%s has wrong digest, expected %s, but got %s",
			pkg.Name(), pkg.Version(), checksum, pkg.ManifestDigest)
	}

	return true, nil
}

// Helper functions

func parseJSON(reader io.Reader, v interface{}) error {
	data, err := io.ReadAll(reader)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, v)
}

// extractLayer extracts an OCI layer to the target directory
func extractLayer(reader io.Reader, targetDir string, descriptor ocispec.Descriptor) error {
	// Create a temporary file for the layer
	tempFile, err := os.CreateTemp("", "layer-*.tar.gz")
	if err != nil {
		return fmt.Errorf("failed to create temp file for layer: %v", err)
	}
	tempPath := tempFile.Name()
	defer os.Remove(tempPath)

	// Copy layer content to temp file
	if _, err := io.Copy(tempFile, reader); err != nil {
		tempFile.Close()
		return fmt.Errorf("failed to write layer to temp file: %v", err)
	}
	tempFile.Close()

	// Verify layer digest
	if err := verifyLayerDigest(tempPath, descriptor.Digest.String()); err != nil {
		return fmt.Errorf("layer digest verification failed: %v", err)
	}

	// Extract based on media type
	switch descriptor.MediaType {
	case "application/vnd.oci.image.layer.v1.tar",
		"application/vnd.oci.image.layer.v1.tar+gzip",
		"application/vnd.docker.image.rootfs.diff.tar.gzip":
		// Extract tar/tar.gz layer
		return extractTarLayer(tempPath, targetDir, descriptor.MediaType)
	default:
		// For unknown media types, just copy the file
		log.Warnf("Unknown layer media type: %s, treating as regular file", descriptor.MediaType)
		return extractTarLayer(tempPath, targetDir, "application/vnd.oci.image.layer.v1.tar+gzip")
	}
}

func verifyLayerDigest(filePath string, expectedDigest string) error {
	file, err := os.Open(filePath)
	if err != nil {
		return err
	}
	defer file.Close()

	hasher := sha256.New()
	if _, err := io.Copy(hasher, file); err != nil {
		return err
	}

	actualDigest := fmt.Sprintf("sha256:%x", hasher.Sum(nil))
	if actualDigest != expectedDigest {
		return fmt.Errorf("digest mismatch: expected %s, got %s", expectedDigest, actualDigest)
	}

	return nil
}

func extractTarLayer(tarPath string, targetDir string, mediaType string) error {
	// Open the tar file (possibly gzipped)
	file, err := os.Open(tarPath)
	if err != nil {
		return err
	}
	defer file.Close()

	var reader io.Reader = file

	// If it's gzipped, wrap with gzip reader
	if mediaType == "application/vnd.oci.image.layer.v1.tar+gzip" ||
		mediaType == "application/vnd.docker.image.rootfs.diff.tar.gzip" {
		gzReader, err := openGzipReader(file)
		if err != nil {
			return fmt.Errorf("failed to create gzip reader: %v", err)
		}
		defer gzReader.Close()
		reader = gzReader
	}

	// Extract tar contents
	return extractTar(reader, targetDir)
}

func openGzipReader(r io.Reader) (io.ReadCloser, error) {
	return gzip.NewReader(r)
}

func extractTar(reader io.Reader, targetDir string) error {
	tarReader := tar.NewReader(reader)

	for {
		header, err := tarReader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("failed to read tar header: %v", err)
		}

		targetPath := filepath.Join(targetDir, header.Name)

		// Security check: ensure the path doesn't escape target directory
		if !filepath.HasPrefix(filepath.Clean(targetPath), filepath.Clean(targetDir)) {
			return fmt.Errorf("illegal file path in tar: %s", header.Name)
		}

		switch header.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(targetPath, os.FileMode(header.Mode)); err != nil {
				return fmt.Errorf("failed to create directory %s: %v", targetPath, err)
			}
		case tar.TypeReg:
			// Create parent directory if needed
			if err := os.MkdirAll(filepath.Dir(targetPath), 0755); err != nil {
				return fmt.Errorf("failed to create parent directory for %s: %v", targetPath, err)
			}

			// Create and write file
			outFile, err := os.OpenFile(targetPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, os.FileMode(header.Mode))
			if err != nil {
				return fmt.Errorf("failed to create file %s: %v", targetPath, err)
			}

			if _, err := io.Copy(outFile, tarReader); err != nil {
				outFile.Close()
				return fmt.Errorf("failed to write file %s: %v", targetPath, err)
			}
			outFile.Close()

		case tar.TypeSymlink:
			// Create parent directory if needed
			if err := os.MkdirAll(filepath.Dir(targetPath), 0755); err != nil {
				return fmt.Errorf("failed to create parent directory for symlink %s: %v", targetPath, err)
			}

			if err := os.Symlink(header.Linkname, targetPath); err != nil {
				return fmt.Errorf("failed to create symlink %s: %v", targetPath, err)
			}

		default:
			log.Warnf("Unsupported tar entry type %d for %s", header.Typeflag, header.Name)
		}
	}

	return nil
}

// Cleanup removes temporary files associated with this package
func (pkg *ociPackage) Cleanup() error {
	if pkg.TempDir != "" {
		return os.RemoveAll(pkg.TempDir)
	}
	return nil
}
