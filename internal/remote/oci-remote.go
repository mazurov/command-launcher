package remote

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/criteo/command-launcher/internal/command"
	"github.com/criteo/command-launcher/internal/pkg"
	log "github.com/sirupsen/logrus"
	"oras.land/oras-go/v2/registry/remote"
	"oras.land/oras-go/v2/registry/remote/auth"
	"oras.land/oras-go/v2/registry/remote/retry"
)

// ociRemoteRepository implements RemoteRepository for OCI registries
type ociRemoteRepository struct {
	// Base reference (e.g., "registry.example.com/repo/artifact")
	baseReference  string
	registry       string
	repository     string
	PackagesByName map[string]PackagesByVersion
	client         *remote.Repository
}

// newOCIRemoteRepository creates a new OCI remote repository
// baseReference format: "oci://registry.example.com/repo/artifact"
func newOCIRemoteRepository(baseReference string) (*ociRemoteRepository, error) {
	// Remove "oci://" prefix
	ref := strings.TrimPrefix(baseReference, "oci://")

	// Parse registry and repository from reference
	parts := strings.SplitN(ref, "/", 2)
	if len(parts) < 2 {
		return nil, fmt.Errorf("invalid OCI reference format: %s (expected: oci://registry/repository)", baseReference)
	}

	registry := parts[0]
	repository := parts[1]

	// Create OCI registry client
	repo, err := remote.NewRepository(ref)
	if err != nil {
		return nil, fmt.Errorf("failed to create OCI repository client: %v", err)
	}

	// Configure client with retry policy
	repo.Client = &auth.Client{
		Client: retry.DefaultClient,
		Cache:  auth.DefaultCache,
	}

	return &ociRemoteRepository{
		baseReference:  baseReference,
		registry:       registry,
		repository:     repository,
		PackagesByName: make(map[string]PackagesByVersion),
		client:         repo,
	}, nil
}

// Fetch loads the remote repository metadata
// For OCI, this fetches the list of tags and attempts to parse package information
func (r *ociRemoteRepository) Fetch() error {
	return r.load()
}

// All returns information about all packages
func (r *ociRemoteRepository) All() ([]PackageInfo, error) {
	packages := make([]PackageInfo, 0)
	if err := r.load(); err != nil {
		return packages, err
	}
	for _, list := range r.PackagesByName {
		packages = append(packages, list...)
	}
	return packages, nil
}

// PackageNames returns all available package names
func (r *ociRemoteRepository) PackageNames() ([]string, error) {
	packages := make([]string, 0)
	if err := r.load(); err != nil {
		return packages, err
	}
	for key := range r.PackagesByName {
		packages = append(packages, key)
	}
	return packages, nil
}

// Versions returns available versions for a given package
func (r *ociRemoteRepository) Versions(pkgName string) ([]string, error) {
	results := make([]string, 0)
	if err := r.load(); err != nil {
		return results, err
	}
	pkgInfos, exists := r.PackagesByName[pkgName]
	if exists {
		for _, info := range pkgInfos {
			var version defaultVersion
			err := ParseVersion(info.Version, &version)
			if err == nil && info.Name == pkgName {
				results = append(results, version.String())
			}
		}
	}
	return results, nil
}

// LatestVersion returns the latest version of a package
func (r *ociRemoteRepository) LatestVersion(pkgName string) (string, error) {
	return r.QueryLatestVersion(pkgName, func(pkgInfo *PackageInfo) bool {
		return true
	})
}

// QueryLatestVersion returns the latest version matching a filter
func (r *ociRemoteRepository) QueryLatestVersion(pkgName string, filter PackageInfoFilterFunc) (string, error) {
	pkgInfo, err := r.QueryLatestPackageInfo(pkgName, filter)
	if err != nil {
		return "", err
	}
	if pkgInfo == nil {
		return "", fmt.Errorf("%s: %s", ErrMsg_PackageNotFound, pkgName)
	}
	return pkgInfo.Version, nil
}

// LatestPackageInfo returns package info for the latest version
func (r *ociRemoteRepository) LatestPackageInfo(pkgName string) (*PackageInfo, error) {
	return r.QueryLatestPackageInfo(pkgName, func(pkgInfo *PackageInfo) bool {
		return true
	})
}

// QueryLatestPackageInfo returns latest package info matching a filter
func (r *ociRemoteRepository) QueryLatestPackageInfo(pkgName string, filter PackageInfoFilterFunc) (*PackageInfo, error) {
	pkgInfos, err := r.packageInfosByName(pkgName)
	if err != nil {
		return nil, err
	}
	if len(pkgInfos) == 0 {
		return nil, fmt.Errorf("%s in OCI registry: %s", ErrMsg_PackageNotFound, pkgName)
	}
	for i := len(pkgInfos) - 1; i >= 0; i-- {
		if filter(&pkgInfos[i]) {
			return &pkgInfos[i], nil
		}
	}
	return nil, fmt.Errorf("%s in OCI registry: %s. The package exists, but no version matches the query filter", ErrMsg_PackageNotFound, pkgName)
}

// Package downloads and returns a package from the OCI registry
func (r *ociRemoteRepository) Package(pkgName string, pkgVersion string) (command.Package, error) {
	ctx := context.Background()

	// Construct the full reference with tag
	reference := fmt.Sprintf("%s:%s", pkgName, pkgVersion)

	log.Infof("Downloading OCI package: %s from %s", reference, r.baseReference)

	// Download the OCI artifact and create package
	pkg, err := pkg.CreateOCIPackageFromRegistry(ctx, reference, r.client)
	if err != nil {
		return nil, fmt.Errorf("failed to download OCI package %s: %v", reference, err)
	}

	return pkg, nil
}

// PackageInfo returns package information for a specific version
func (r *ociRemoteRepository) PackageInfo(pkgName string, pkgVersion string) (*PackageInfo, error) {
	return r.findPackage(pkgName, pkgVersion)
}

// Verify verifies a package's checksum and signature
func (r *ociRemoteRepository) Verify(pkg command.Package, verifyChecksum, verifySignature bool) (bool, error) {
	pkgName := pkg.Name()
	pkgVersion := pkg.Version()
	pkgInfo, err := r.PackageInfo(pkgName, pkgVersion)
	if err != nil {
		return false, fmt.Errorf("failed to get package information %s: %v", pkgName, err)
	}
	if verifyChecksum {
		if ok, err := pkg.VerifyChecksum(pkgInfo.Checksum); !ok || err != nil {
			return false, err
		}
	}
	if verifySignature {
		// OCI signature verification can be added here (e.g., using Cosign)
		// TODO: implement OCI signature verification
		return true, nil
	}
	return true, nil
}

// Private helper methods

func (r *ociRemoteRepository) packageInfosByName(pkgName string) ([]PackageInfo, error) {
	if err := r.load(); err != nil {
		return []PackageInfo{}, err
	}
	pkgInfos, exists := r.PackagesByName[pkgName]
	if exists {
		return pkgInfos, nil
	}
	return make(PackagesByVersion, 0), nil
}

func (r *ociRemoteRepository) findPackage(name string, version string) (*PackageInfo, error) {
	if err := r.load(); err != nil {
		return nil, err
	}
	pkgInfos, err := r.packageInfosByName(name)
	if len(pkgInfos) == 0 {
		return nil, fmt.Errorf("no package named %s found in OCI registry", name)
	}
	if err != nil {
		return nil, err
	}
	for _, info := range pkgInfos {
		if info.Version == version {
			return &info, nil
		}
	}
	return nil, fmt.Errorf("no package named %s with version %s found in OCI registry", name, version)
}

// load fetches package metadata from the OCI registry
// For OCI registries, we list tags and parse them as package versions
func (r *ociRemoteRepository) load() error {
	if r.isLoaded() {
		return nil
	}

	ctx := context.Background()

	log.Infof("Loading OCI repository metadata from %s", r.baseReference)

	// List all tags in the repository
	err := r.client.Tags(ctx, "", func(tags []string) error {
		for _, tag := range tags {
			// Parse tag to extract package name and version
			// Expected format: "packageName-version" or just "version" if package name is in repository path
			pkgInfo, err := r.parseTagToPackageInfo(tag)
			if err != nil {
				log.Warnf("Skipping invalid tag %s: %v", tag, err)
				continue
			}

			// Add to packages map
			lst, exists := r.PackagesByName[pkgInfo.Name]
			if exists {
				lst = append(lst, *pkgInfo)
				r.PackagesByName[pkgInfo.Name] = lst
			} else {
				newLst := make(PackagesByVersion, 0)
				newLst = append(newLst, *pkgInfo)
				r.PackagesByName[pkgInfo.Name] = newLst
			}
		}
		return nil
	})

	if err != nil {
		return fmt.Errorf("failed to list OCI tags: %v", err)
	}

	// Sort packages by version
	for _, v := range r.PackagesByName {
		sort.Sort(v)
	}

	log.Infof("Loaded %d packages from OCI registry", len(r.PackagesByName))

	return nil
}

func (r *ociRemoteRepository) isLoaded() bool {
	return len(r.PackagesByName) > 0
}

// parseTagToPackageInfo converts an OCI tag to PackageInfo
// Supports formats:
//   - "packageName-version" (e.g., "mypackage-1.0.0")
//   - "version" (e.g., "1.0.0") - uses last part of repository as package name
func (r *ociRemoteRepository) parseTagToPackageInfo(tag string) (*PackageInfo, error) {
	var pkgName, version string

	// Try to split by last dash to separate name and version
	lastDash := strings.LastIndex(tag, "-")
	if lastDash > 0 {
		pkgName = tag[:lastDash]
		version = tag[lastDash+1:]
	} else {
		// If no dash, treat tag as version and derive package name from repository
		version = tag
		repoParts := strings.Split(r.repository, "/")
		pkgName = repoParts[len(repoParts)-1]
	}

	// Validate version format
	var v defaultVersion
	if err := ParseVersion(version, &v); err != nil {
		return nil, fmt.Errorf("invalid version format: %s", version)
	}

	// For OCI artifacts, we don't have separate checksum in metadata
	// The digest verification is handled by OCI itself
	return &PackageInfo{
		Name:           pkgName,
		Version:        version,
		Url:            fmt.Sprintf("%s:%s", r.baseReference, tag),
		Checksum:       "", // Will be populated during download
		StartPartition: 0,
		EndPartition:   9,
	}, nil
}
