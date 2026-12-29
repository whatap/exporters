package ocisign

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"runtime"
)

// maxKeyFileBytes bounds the key file size. A 4096-bit PKCS#8 PEM key is about
// 3.3 KiB, so 16 KiB leaves room without reading an arbitrary file into memory.
const maxKeyFileBytes = 16 << 10

// LoadKeyFile reads a PEM private key file for Credentials.PrivateKeyPEM. The
// path must name a regular file (a symbolic link is refused), of at most
// 16 KiB, that group and others can neither read nor write (mode 0600 or
// stricter). Error messages never contain file content.
func LoadKeyFile(path string) ([]byte, error) {
	if path == "" {
		return nil, errors.New("ocisign: private key file path is empty")
	}
	before, err := os.Lstat(path)
	if err != nil {
		return nil, fmt.Errorf("ocisign: private key file: %w", err)
	}
	if err := checkKeyFile(before); err != nil {
		return nil, err
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("ocisign: private key file: %w", err)
	}
	defer f.Close()
	// Check the opened file again so a swap between Lstat and Open (for
	// example to a symbolic link) cannot bypass the checks above.
	after, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("ocisign: private key file: %w", err)
	}
	if !os.SameFile(before, after) {
		return nil, errors.New("ocisign: private key file changed while it was being opened")
	}
	if err := checkKeyFile(after); err != nil {
		return nil, err
	}
	data, err := io.ReadAll(io.LimitReader(f, maxKeyFileBytes+1))
	if err != nil {
		return nil, fmt.Errorf("ocisign: private key file: %w", err)
	}
	if len(data) > maxKeyFileBytes {
		return nil, errTooLarge()
	}
	if len(data) == 0 {
		return nil, errors.New("ocisign: private key file is empty")
	}
	return data, nil
}

func checkKeyFile(info fs.FileInfo) error {
	mode := info.Mode()
	switch {
	case mode&fs.ModeSymlink != 0:
		return errors.New("ocisign: private key file is a symbolic link; configure the path of the real file")
	case !mode.IsRegular():
		return errors.New("ocisign: private key file is not a regular file")
	case permissionBitsApply() && mode.Perm()&0o077 != 0:
		return errors.New("ocisign: private key file must not be readable or writable by group or others (chmod 600)")
	case info.Size() > maxKeyFileBytes:
		return errTooLarge()
	}
	return nil
}

// permissionBitsApply is false on Windows, where Go reports synthetic mode
// bits (0666 or 0444) that say nothing about who can read the file.
func permissionBitsApply() bool { return runtime.GOOS != "windows" }

func errTooLarge() error {
	return fmt.Errorf("ocisign: private key file is larger than %d bytes", maxKeyFileBytes)
}
