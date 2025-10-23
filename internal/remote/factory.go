package remote

import (
	"strings"

	log "github.com/sirupsen/logrus"
)

// CreateRemoteRepository creates the appropriate RemoteRepository implementation
// based on the URL scheme:
//   - "oci://" prefix: Creates an OCI registry repository
//   - Otherwise: Creates a default HTTP/HTTPS repository
func CreateRemoteRepository(repoRootUrl string) RemoteRepository {
	// Check if it's an OCI registry URL
	if strings.HasPrefix(repoRootUrl, "oci://") {
		log.Infof("Creating OCI remote repository for: %s", repoRootUrl)
		repo, err := newOCIRemoteRepository(repoRootUrl)
		if err != nil {
			log.Errorf("Failed to create OCI remote repository: %v", err)
			// Fall back to default repository
			return newRemoteRepository(repoRootUrl)
		}
		return repo
	}

	// Default: HTTP/HTTPS repository
	return newRemoteRepository(repoRootUrl)
}
