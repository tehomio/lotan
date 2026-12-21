//go:build !linux && !darwin

package disk

func statfsPlatform(string) (MountInfo, error) {
	return MountInfo{}, ErrStatFSUnsupported
}
