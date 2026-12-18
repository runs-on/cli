package cli

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func zipOf(name string, body []byte) []byte {
	var b bytes.Buffer
	w := zip.NewWriter(&b)
	f, _ := w.Create(name)
	_, _ = f.Write(body)
	_ = w.Close()
	return b.Bytes()
}

func debOf(path string, body []byte) []byte {
	var tgz bytes.Buffer
	gz := gzip.NewWriter(&tgz)
	tw := tar.NewWriter(gz)
	_ = tw.WriteHeader(&tar.Header{Name: "./usr/", Typeflag: tar.TypeDir, Mode: 0o755})
	_ = tw.WriteHeader(&tar.Header{Name: "./" + path, Mode: 0o755, Size: int64(len(body))})
	_, _ = tw.Write(body)
	_ = tw.Close()
	_ = gz.Close()
	var b bytes.Buffer
	b.WriteString("!<arch>\n")
	for _, m := range []struct {
		name string
		body []byte
	}{{"debian-binary", []byte("2.0\n")}, {"control.tar.gz", []byte("odd")}, {"data.tar.gz", tgz.Bytes()}} {
		fmt.Fprintf(&b, "%-16s%-12d%-6d%-6d%-8s%-10d`\n", m.name, 0, 0, 0, "100644", len(m.body))
		b.Write(m.body)
		if len(m.body)%2 == 1 {
			b.WriteByte('\n')
		}
	}
	return b.Bytes()
}

// Each of AWS's layouts yields the binary, and a download that does not
// match its pinned checksum installs nothing.
func TestWritePlugin(t *testing.T) {
	bin := []byte("#!plugin")
	for _, tc := range []struct {
		name   string
		data   []byte
		build  pluginBuild
		tamper bool
	}{
		{name: "mac zip", data: zipOf("b/bin/p", bin), build: pluginBuild{path: "mac/b.zip", member: []string{"b/bin/p"}}},
		{name: "windows nested zip", data: zipOf("package.zip", zipOf("bin/p.exe", bin)), build: pluginBuild{path: "windows/w.zip", member: []string{"package.zip", "bin/p.exe"}}},
		{name: "linux deb", data: debOf("usr/local/bin/p", bin), build: pluginBuild{path: "ubuntu/p.deb", member: []string{"data.tar.gz", "usr/local/bin/p"}}},
		{name: "tampered", data: zipOf("b/bin/p", bin), build: pluginBuild{path: "mac/b.zip", member: []string{"b/bin/p"}}, tamper: true},
	} {
		sum := sha256.Sum256(tc.data)
		tc.build.sha256 = hex.EncodeToString(sum[:])
		if tc.tamper {
			tc.data = append(tc.data, 0)
		}
		path := filepath.Join(t.TempDir(), "roc", "plugin")
		err := writePlugin(tc.data, tc.build, path)
		got, readErr := os.ReadFile(path)
		if tc.tamper {
			if err == nil || readErr == nil {
				t.Errorf("%s: installed (%v)", tc.name, err)
			}
			continue
		}
		info, statErr := os.Stat(path)
		if err != nil || !bytes.Equal(got, bin) || statErr != nil || info.Mode().Perm()&0o100 == 0 {
			t.Errorf("%s: %v, %q", tc.name, err, got)
		}
	}
}

func TestVersionBefore(t *testing.T) {
	for _, tc := range []struct {
		v    string
		want bool
	}{{"1.2.896.0", false}, {"1.2.497.0", false}, {"1.2.463.0", true}, {"1.10.0.0", false}, {"1.2", true}, {"unknown", true}} {
		if got := versionBefore(tc.v, "1.2.497.0"); got != tc.want {
			t.Errorf("versionBefore(%q) = %v", tc.v, got)
		}
	}
}
