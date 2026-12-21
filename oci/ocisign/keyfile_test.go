package ocisign

import (
	"bytes"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// writeKeyFile writes data into a fresh directory and gives the file exactly
// mode, whatever the umask is.
func writeKeyFile(t *testing.T, data []byte, mode fs.FileMode) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "oci_api_key.pem")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write the key file: %v", err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatalf("chmod the key file: %v", err)
	}
	return path
}

func skipWithoutPermissionBits(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no POSIX permission bits")
	}
}

// keyFileContent is a key file as the OCI console writes it: the PEM block and
// a label line.
func keyFileContent(t *testing.T) []byte {
	t.Helper()
	return append(pkcs8PEM(t, testKey(t)), "OCI_API_KEY\n"...)
}

func keyFileTokens(data []byte) []string {
	return leakTokens(Credentials{PrivateKeyPEM: data})
}

func assertLoadFails(t *testing.T, path string, data []byte, wantErr string) error {
	t.Helper()
	got, err := LoadKeyFile(path)
	if err == nil {
		t.Fatalf("LoadKeyFile succeeded, want an error containing %q", wantErr)
	}
	if got != nil {
		t.Errorf("LoadKeyFile returned %d bytes together with an error", len(got))
	}
	if !strings.Contains(err.Error(), wantErr) {
		t.Errorf("error = %q, want it to contain %q", err, wantErr)
	}
	assertNoLeak(t, "LoadKeyFile error", err.Error(), keyFileTokens(data))
	return err
}

func TestLoadKeyFileAcceptsOwnerOnlyFile(t *testing.T) {
	data := keyFileContent(t)
	for _, mode := range []fs.FileMode{0o600, 0o400} {
		t.Run(mode.String(), func(t *testing.T) {
			path := writeKeyFile(t, data, mode)

			got, err := LoadKeyFile(path)
			if err != nil {
				t.Fatalf("LoadKeyFile: %v", err)
			}
			if !bytes.Equal(got, data) {
				t.Fatalf("LoadKeyFile returned %d bytes that differ from the %d bytes written", len(got), len(data))
			}

			// The bytes are what New expects.
			c := testCredentials(t)
			c.PrivateKeyPEM = got
			s, err := New(c)
			if err != nil {
				t.Fatalf("New with the loaded key: %v", err)
			}
			r := newRequest(t, http.MethodGet, testEndpoint+"/20180401/metrics", nil)
			r.Header.Set("Date", testDate)
			if err := s.Sign(r, nil); err != nil {
				t.Fatalf("Sign: %v", err)
			}
			assertSigned(t, r, &testKey(t).PublicKey, headersNoBody, lines(testDateLine, "(request-target): get /20180401/metrics", testHostLine))
		})
	}
}

func TestLoadKeyFileRejectsGroupOrOtherAccess(t *testing.T) {
	skipWithoutPermissionBits(t)
	data := keyFileContent(t)
	modes := []fs.FileMode{
		0o640, // group can read
		0o620, // group can write
		0o660,
		0o604, // others can read
		0o602, // others can write
		0o606,
		0o644,
		0o664,
		0o666,
		0o440,
		0o404,
		0o777,
	}
	for _, mode := range modes {
		t.Run(mode.String(), func(t *testing.T) {
			path := writeKeyFile(t, data, mode)

			assertLoadFails(t, path, data, "ocisign: private key file must not be readable or writable by group or others (chmod 600)")
		})
	}
}

func TestLoadKeyFileRejectsSymbolicLink(t *testing.T) {
	data := keyFileContent(t)
	target := writeKeyFile(t, data, 0o600)
	link := filepath.Join(t.TempDir(), "link.pem")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("cannot create a symbolic link: %v", err)
	}

	// The file itself is fine; only the link is refused.
	if _, err := LoadKeyFile(target); err != nil {
		t.Fatalf("LoadKeyFile on the real file: %v", err)
	}
	assertLoadFails(t, link, data, "ocisign: private key file is a symbolic link")
}

func TestLoadKeyFileRejectsNonRegularFile(t *testing.T) {
	t.Run("directory", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "keys")
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}

		assertLoadFails(t, dir, nil, "ocisign: private key file is not a regular file")
	})

	t.Run("device", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("no device file to test with")
		}

		assertLoadFails(t, os.DevNull, nil, "ocisign: private key file is not a regular file")
	})
}

func TestLoadKeyFileSizeLimit(t *testing.T) {
	// The documented limit is 16 KiB.
	const limit = 16384
	key := keyFileContent(t)
	padded := func(size int) []byte {
		return append(append([]byte{}, key...), bytes.Repeat([]byte("\n"), size-len(key))...)
	}

	t.Run("a file of exactly the limit is read", func(t *testing.T) {
		data := padded(limit)
		path := writeKeyFile(t, data, 0o600)

		got, err := LoadKeyFile(path)
		if err != nil {
			t.Fatalf("LoadKeyFile: %v", err)
		}
		if !bytes.Equal(got, data) {
			t.Errorf("LoadKeyFile returned %d bytes, want the %d bytes written", len(got), len(data))
		}
	})

	for name, size := range map[string]int{"one byte over the limit": limit + 1, "1 MiB": 1 << 20} {
		t.Run(name, func(t *testing.T) {
			data := padded(size)
			path := writeKeyFile(t, data, 0o600)

			assertLoadFails(t, path, data, "ocisign: private key file is larger than 16384 bytes")
		})
	}
}

func TestLoadKeyFileRejectsMissingOrEmptyFile(t *testing.T) {
	t.Run("missing file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "absent.pem")

		err := assertLoadFails(t, path, nil, "ocisign: private key file: ")
		if !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("error = %q, want errors.Is(fs.ErrNotExist)", err)
		}
	})

	t.Run("empty path", func(t *testing.T) {
		assertLoadFails(t, "", nil, "ocisign: private key file path is empty")
	})

	t.Run("empty file", func(t *testing.T) {
		path := writeKeyFile(t, nil, 0o600)

		assertLoadFails(t, path, nil, "ocisign: private key file is empty")
	})
}

func TestLoadKeyFileReportsUnreadableFile(t *testing.T) {
	skipWithoutPermissionBits(t)
	if os.Geteuid() == 0 {
		t.Skip("root can read a file of mode 000")
	}
	data := keyFileContent(t)
	path := writeKeyFile(t, data, 0o000)

	err := assertLoadFails(t, path, data, "ocisign: private key file: ")
	if !errors.Is(err, fs.ErrPermission) {
		t.Errorf("error = %q, want errors.Is(fs.ErrPermission)", err)
	}
}

// What LoadKeyFile returns for a file that is not a key reaches New, and
// neither error repeats the file content.
func TestLoadKeyFileThenNewDoesNotEchoContent(t *testing.T) {
	data := []byte("leakmarker-password=not-a-key-but-still-secret\n")
	path := writeKeyFile(t, data, 0o600)

	got, err := LoadKeyFile(path)
	if err != nil {
		t.Fatalf("LoadKeyFile: %v", err)
	}
	c := testCredentials(t)
	c.PrivateKeyPEM = got
	_, err = New(c)
	if err == nil {
		t.Fatal("New accepted a file that holds no key")
	}
	assertNoLeak(t, "New error", err.Error(), append(keyFileTokens(data), "not-a-key", "password"))
}
