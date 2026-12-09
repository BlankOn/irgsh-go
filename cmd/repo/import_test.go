package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/blankon/irgsh-go/internal/chief/domain"
	"github.com/blankon/irgsh-go/pkg/systemutil"
)

func TestCollectKeyrings_FindsKeyringsInEveryDirectory(t *testing.T) {
	base := t.TempDir()
	// A derivative worker: its own key in /etc/apt/trusted.gpg.d, the Debian
	// archive keys only in /usr/share/keyrings.
	aptDir := filepath.Join(base, "etc")
	shareDir := filepath.Join(base, "share")
	for _, dir := range []string{aptDir, shareDir} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
	}
	write := func(dir, name string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("key"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	write(aptDir, "blankon.key.chroot.gpg")
	write(shareDir, "debian-archive-keyring.gpg")
	write(shareDir, "debian-archive-trixie-automatic.asc")
	write(shareDir, "debian-archive-bookworm-automatic.pgp") // apt cannot read .pgp
	write(shareDir, "README")

	dest := filepath.Join(base, "sandbox")
	linked, err := collectKeyrings([]string{aptDir, shareDir, "/nonexistent"}, "", dest)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if linked != 3 {
		t.Fatalf("expected 3 usable keyrings, got %d", linked)
	}

	entries, _ := os.ReadDir(dest)
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	joined := strings.Join(names, " ")
	for _, want := range []string{"blankon.key.chroot.gpg", "debian-archive-keyring.gpg", "debian-archive-trixie-automatic.asc"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("expected %s to be linked, got %v", want, names)
		}
	}
	if strings.Contains(joined, ".pgp") || strings.Contains(joined, "README") {
		t.Fatalf("only .gpg and .asc keyrings may be linked, got %v", names)
	}
}

func TestCollectKeyrings_SameNameInTwoDirectories(t *testing.T) {
	base := t.TempDir()
	first := filepath.Join(base, "a")
	second := filepath.Join(base, "b")
	for _, dir := range []string{first, second} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "debian-archive-keyring.gpg"), []byte("key"), 0644); err != nil {
			t.Fatal(err)
		}
	}

	dest := filepath.Join(base, "sandbox")
	linked, err := collectKeyrings([]string{first, second}, "", dest)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if linked != 2 {
		t.Fatalf("a name collision must not drop a keyring: linked %d", linked)
	}
}

func TestCollectKeyrings_ExplicitKeyring(t *testing.T) {
	base := t.TempDir()
	keyring := filepath.Join(base, "custom-archive.gpg")
	if err := os.WriteFile(keyring, []byte("key"), 0644); err != nil {
		t.Fatal(err)
	}

	linked, err := collectKeyrings(nil, keyring, filepath.Join(base, "sandbox"))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if linked != 1 {
		t.Fatalf("expected the explicit keyring to be linked, got %d", linked)
	}

	// A keyring the worker does not have must fail loudly rather than
	// silently falling back to no verification.
	if _, err := collectKeyrings(nil, filepath.Join(base, "missing.gpg"), filepath.Join(base, "sandbox2")); err == nil {
		t.Fatal("expected an error for a keyring that is not on the worker")
	}
	if _, err := collectKeyrings(nil, filepath.Join(base, "custom-archive.txt"), filepath.Join(base, "sandbox3")); err == nil {
		t.Fatal("expected an error for a keyring apt cannot read")
	}
}

func TestSignatureHint(t *testing.T) {
	aptOutput := `Get:1 https://kartolo.sby.datautama.net.id/debian sid InRelease [193 kB]
Err:1 https://kartolo.sby.datautama.net.id/debian sid InRelease
  The following signatures couldn't be verified because the public key is not available: NO_PUBKEY 6ED0E7B82643E131 NO_PUBKEY 78DBA3BC47EF2265
E: The repository 'https://kartolo.sby.datautama.net.id/debian sid InRelease' is not signed.`

	hint := signatureHint(aptOutput)
	if hint == "" {
		t.Fatal("a signature failure must produce a hint")
	}
	for _, want := range []string{"6ED0E7B82643E131", "78DBA3BC47EF2265", "debian-archive-keyring", "--keyring", "--insecure"} {
		if !strings.Contains(hint, want) {
			t.Fatalf("expected %q in the hint:\n%s", want, hint)
		}
	}
}

func TestSignatureHint_UnrelatedFailure(t *testing.T) {
	if hint := signatureHint("E: Could not resolve host: kartolo.sby.datautama.net.id"); hint != "" {
		t.Fatalf("a non-signature failure must not produce a signature hint: %s", hint)
	}
}

func TestMissingKeyIDs_Deduplicates(t *testing.T) {
	keys := missingKeyIDs("NO_PUBKEY ABC NO_PUBKEY ABC NO_PUBKEY DEF")
	if len(keys) != 2 || keys[0] != "ABC" || keys[1] != "DEF" {
		t.Fatalf("expected [ABC DEF], got %v", keys)
	}
}

func TestSourceNameOf(t *testing.T) {
	cases := map[string]string{
		"/var/lib/irgsh/repo/imports/job/files/rygel_45.2-1.dsc": "rygel",
		"grub2_2.12-9+deb13u2.dsc":                               "grub2",
		"hello_2.10-5.dsc":                                       "hello",
	}
	for path, want := range cases {
		if got := sourceNameOf(path); got != want {
			t.Fatalf("sourceNameOf(%q) = %q, want %q", path, got, want)
		}
	}
}

// A .dsc usually has no Section or Priority of its own; without supplying
// them reprepro refuses the source with "No priority for '<source>'".
func TestNormalizeSourceMeta(t *testing.T) {
	cases := []struct {
		name         string
		section      string
		priority     string
		wantSection  string
		wantPriority string
	}{
		{"as the index reports it", "net", "optional", "net", "optional"},
		{"legacy source priority", "net", "source", "net", "optional"},
		{"missing priority", "net", "", "net", "optional"},
		{"missing section", "", "optional", "misc", "optional"},
		{"nothing at all", "", "", "misc", "optional"},
		{"whitespace", "  gnome  ", "  extra  ", "gnome", "extra"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			meta := normalizeSourceMeta(tc.section, tc.priority)
			if meta.section != tc.wantSection || meta.priority != tc.wantPriority {
				t.Fatalf("got section=%q priority=%q, want section=%q priority=%q",
					meta.section, meta.priority, tc.wantSection, tc.wantPriority)
			}
		})
	}
}

// The repo config carries upstream components in reprepro's update syntax,
// where "sid-component>our-component" maps one onto the other. Only the
// upstream side is a real component name to fetch.
func TestUpstreamComponents(t *testing.T) {
	cases := map[string]string{
		"main non-free>restricted contrib>extras": "main non-free contrib",
		"main":                  "main",
		"main contrib non-free": "main contrib non-free",
		"":                      "main",
		"   ":                   "main",
	}
	for configured, want := range cases {
		if got := upstreamComponents(configured); got != want {
			t.Fatalf("upstreamComponents(%q) = %q, want %q", configured, got, want)
		}
	}
}

// A chief of 2.1.0 or older sends the two distributions the other way round.
// The worker has to read that as the source suite, or it would build its apt
// sandbox against its own distribution instead of the one being imported from.
func TestImportSubmission_NormalizeLegacyPayload(t *testing.T) {
	var submission importSubmission
	if err := json.Unmarshal([]byte(
		`{"sourceUrl":"http://deb.debian.org/debian","dist":"sid","targetDist":"verbeek"}`), &submission); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	submission.normalize()

	if submission.Dist != "verbeek" {
		t.Errorf("dist = %q, want the distribution being imported into", submission.Dist)
	}
	if submission.SourceDist != "sid" {
		t.Errorf("sourceDist = %q, want the suite imported from", submission.SourceDist)
	}
}

func TestImportSubmission_CarriesTheImporterFromChief(t *testing.T) {
	payload, err := json.Marshal(domain.ImportSubmission{
		PackageNames: []string{"podman"},
		Maintainer:   "Herpiko Dwi Aguno <herpiko@gmail.com>",
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	var submission importSubmission
	if err := json.Unmarshal(payload, &submission); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	if submission.Maintainer != "Herpiko Dwi Aguno <herpiko@gmail.com>" {
		t.Errorf("maintainer = %q, want the importer chief sent", submission.Maintainer)
	}
}

func TestImportSubmission_NormalizeLeavesCurrentPayloadAlone(t *testing.T) {
	submission := importSubmission{Dist: "verbeek", SourceDist: "sid"}

	submission.normalize()

	if submission.Dist != "verbeek" || submission.SourceDist != "sid" {
		t.Errorf("normalize altered a current payload: %+v", submission)
	}
}

// reprepro only upgrades on its own; an import of an older version has to
// remove the newer one first, or it is skipped with "as it has already".
func TestNeedsReplacing(t *testing.T) {
	cases := []struct {
		name     string
		existing []string
		version  string
		force    bool
		want     bool
	}{
		{"not in the repository", nil, "4:25.2.3-2", false, false},
		{"not in the repository, forced", nil, "4:25.2.3-2", true, false},
		{"downgrade", []string{"4:26.8.0.3-2"}, "4:25.2.3-2+deb13u6", false, true},
		{"upgrade", []string{"4:24.2.0-1"}, "4:25.2.3-2", false, true},
		{"same version", []string{"4:25.2.3-2"}, "4:25.2.3-2", false, false},
		{"same version, forced", []string{"4:25.2.3-2"}, "4:25.2.3-2", true, true},
		{"one of several differs", []string{"4:25.2.3-2", "4:26.8.0.3-2"}, "4:25.2.3-2", false, true},
	}
	for _, c := range cases {
		if got := needsReplacing(c.existing, c.version, c.force); got != c.want {
			t.Errorf("%s: needsReplacing(%v, %q, %v) = %v, want %v", c.name, c.existing, c.version, c.force, got, c.want)
		}
	}
}

func TestUniqueLines(t *testing.T) {
	got := uniqueLines("4:26.8.0.3-2\n4:26.8.0.3-2\n\n1.0-1\n")
	if strings.Join(got, ",") != "4:26.8.0.3-2,1.0-1" {
		t.Fatalf("uniqueLines = %v", got)
	}
}

// The .dsc filename drops the epoch, so the version reprepro compares against
// has to come from the file itself.
func TestDscIdentity_ReadsEpochFromSignedDsc(t *testing.T) {
	dsc := `-----BEGIN PGP SIGNED MESSAGE-----
Hash: SHA512

Format: 3.0 (quilt)
Source: libreoffice
Binary: libreoffice, python3-scriptforge
Architecture: any all
Version: 4:25.2.3-2+deb13u6
Checksums-Sha256:
 abc 123 libreoffice_25.2.3.orig.tar.xz
-----BEGIN PGP SIGNATURE-----

iQIzBAEBCgAdFiEE
-----END PGP SIGNATURE-----
`
	path := filepath.Join(t.TempDir(), "libreoffice_25.2.3-2+deb13u6.dsc")
	if err := os.WriteFile(path, []byte(dsc), 0644); err != nil {
		t.Fatal(err)
	}
	source, version, err := dscIdentity(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if source != "libreoffice" || version != "4:25.2.3-2+deb13u6" {
		t.Fatalf("dscIdentity = %q %q", source, version)
	}
}

func TestDscIdentity_MissingVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "broken_1.dsc")
	if err := os.WriteFile(path, []byte("Source: broken\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := dscIdentity(path); err == nil {
		t.Fatal("expected an error for a .dsc without a version")
	}
}

// The imported version has to win over a newer copy already in the
// repository, or a sibling's exact-version dependency cannot be satisfied.
func TestPinStanza(t *testing.T) {
	want := "Package: libreoffice-core-nogui\nPin: version 4:25.2.3-2+deb13u6\nPin-Priority: 990\n"
	if got := pinStanza("libreoffice-core-nogui", "4:25.2.3-2+deb13u6"); got != want {
		t.Fatalf("pinStanza = %q, want %q", got, want)
	}
}

func TestFirstFieldAwk_ReadsLargeOutputToTheEnd(t *testing.T) {
	large := "{ printf 'Package: linux\\nVersion: 6.17-1\\n'; head -c 4194304 /dev/zero | tr '\\0' 'x'; printf '\\nPackage: other\\n'; }"
	logPath := filepath.Join(t.TempDir(), "import.log")

	for field, want := range map[string]string{"Package": "linux", "Version": "6.17-1"} {
		out, err := systemutil.CmdExecContext(context.Background(), large+" | "+firstFieldAwk(field), "read "+field, logPath)
		if err != nil {
			t.Fatalf("%s: %v", field, err)
		}
		if got := strings.TrimSpace(lastLine(out)); got != want {
			t.Fatalf("%s = %q, want %q", field, got, want)
		}
	}
}
