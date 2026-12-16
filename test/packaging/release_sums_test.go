package packaging

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestReleaseSumsAreFlat: a GitHub Release holds every file under its
// base name, so the SHA256SUMS published with it must name the files that
// way. The build's own SHA256SUMS names them by their path in
// dist/VERSION/ (images/..., macos/...); published as it was, "sha256sum
// -c --ignore-missing SHA256SUMS" beside downloaded files skipped every
// file that had been in a folder (the macOS packages and the images of
// 0.1.0) without a word. publish-release.sh uploads the list made by
// flat-sums.sh instead.
func TestReleaseSumsAreFlat(t *testing.T) {
	pub := read(t, "scripts/publish-release.sh")
	for _, want := range []string{
		`bash "$ROOT/scripts/flat-sums.sh" "$DIST/SHA256SUMS" >"$FLAT/SHA256SUMS"`,
		`find . -type f ! -path ./SHA256SUMS`,
		`args=("$FLAT/SHA256SUMS")`,
		// The directory's own list is still checked as it is.
		`(cd "$DIST" && sha256sum --quiet -c SHA256SUMS)`,
		"sha256sum -c --ignore-missing SHA256SUMS",
	} {
		if !strings.Contains(pub, want) {
			t.Errorf("scripts/publish-release.sh lacks %q", want)
		}
	}
	if fi, err := os.Stat(filepath.Join(root, "scripts/flat-sums.sh")); err != nil || (runtime.GOOS != "windows" && fi.Mode()&0o111 == 0) {
		t.Errorf("scripts/flat-sums.sh: %v, mode %v", err, fi)
	}

	bash, err := exec.LookPath("bash")
	if err != nil || runtime.GOOS != "linux" {
		t.Skip("flat-sums.sh itself is run on Linux with bash")
	}
	a, b, c := strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("c", 64)
	run := func(list string) (string, error) {
		t.Helper()
		in := filepath.Join(t.TempDir(), "SHA256SUMS")
		if err := os.WriteFile(in, []byte(list), 0o600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(bash, filepath.Join(root, "scripts/flat-sums.sh"), in)
		cmd.Env = append(os.Environ(), "LC_ALL=C")
		out, err := cmd.Output()
		return string(out), err
	}
	// As release.sh writes it: sorted by path, folders in the names.
	out, err := run(a + "  bwf_0.1.0_amd64.deb\n" + b + "  images/bwf-0.1.0.oci.tar\n" + c + "  macos/bwf-0.1.0-macos-user.pkg\n")
	want := b + "  bwf-0.1.0.oci.tar\n" + c + "  bwf-0.1.0-macos-user.pkg\n" + a + "  bwf_0.1.0_amd64.deb\n"
	if err != nil || out != sortLines(want) {
		t.Errorf("flat list:\n%s(%v), want\n%s", out, err, sortLines(want))
	}
	if strings.Contains(out, "/") {
		t.Errorf("a folder is left in the list:\n%s", out)
	}
	// Two files that would be one asset.
	if out, err := run(a + "  images/x.tar\n" + b + "  macos/x.tar\n"); err == nil {
		t.Errorf("two files with one name were accepted:\n%s", out)
	}
	// Not sha256sum's text format (binary mode has " *"), and no list.
	for _, bad := range []string{a + " *x.tar\n", "not a sum  x.tar\n", a[:63] + "  x.tar\n", ""} {
		if out, err := run(bad); err == nil {
			t.Errorf("%q was accepted:\n%s", bad, out)
		}
	}
}

// sortLines sorts a list's lines by file name in byte order, as
// flat-sums.sh does (the sums here are all one letter, so the name
// decides).
func sortLines(s string) string {
	lines := strings.Split(strings.TrimSuffix(s, "\n"), "\n")
	for i := range lines {
		for j := i + 1; j < len(lines); j++ {
			if lines[j][66:] < lines[i][66:] {
				lines[i], lines[j] = lines[j], lines[i]
			}
		}
	}
	return strings.Join(lines, "\n") + "\n"
}
