//go:build !linux

package imgimport

import "errors"

// OpenContainerd is only supported on Linux guest VMs running k3s containerd.
func OpenContainerd(socketPath, namespace string) (Store, error) {
	return nil, errors.New("image-importer is only supported on Linux")
}
