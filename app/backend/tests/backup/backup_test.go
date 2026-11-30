package backup_test

import (
	"archive/tar"
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"testing"
	"time"

	"filippo.io/age"
	"github.com/wheakerd/veilpost/app/backend/internal/backup"
)

const passphrase = "throwaway-test-passphrase"

// fastScrypt keeps a test from spending 256 MiB and seconds per file.
func fastScrypt(t *testing.T) {
	t.Helper()
	t.Cleanup(backup.SetWorkFactor(10))
}

func sampleArchive() backup.Archive {
	key := make([]byte, backup.KeySize)
	rand.Read(key)
	return backup.Archive{
		Key: key,
		Manifest: backup.Manifest{
			Application:   backup.Application{Version: "v0.0.0-test", Commit: "abc"},
			SchemaVersion: 1,
			CreatedAt:     time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC),
			Tables: []backup.Table{
				{Name: "users", Columns: []string{"id", "username"}, Rows: 2, Data: []byte("a\talice\nb\tbob\n")},
				{Name: "nodes", Columns: []string{"id"}, Rows: 0, Data: []byte{}},
			},
			Excluded: []string{"sessions"},
		},
	}
}

func TestRoundTripKeepsEveryTableAndTheKey(t *testing.T) {
	fastScrypt(t)
	archive := sampleArchive()
	data, err := backup.Encrypt(passphrase, archive)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(data, []byte("age-encryption.org/v1\n-> scrypt ")) {
		t.Fatal("a backup must be a standard age file with one scrypt recipient")
	}
	read, err := backup.Decrypt(bytes.NewReader(data), passphrase)
	if err != nil {
		t.Fatal(err)
	}
	// Failures name the fields that differ, never their contents.
	var differ []string
	for name, same := range map[string]bool{
		"key": bytes.Equal(read.Key, archive.Key), "format": read.Manifest.Format == backup.Format,
		"formatVersion": read.Manifest.FormatVersion == backup.FormatVersion, "schemaVersion": read.Manifest.SchemaVersion == 1,
		"createdAt": read.Manifest.CreatedAt.Equal(archive.Manifest.CreatedAt), "application": read.Manifest.Application == archive.Manifest.Application,
		"excluded": slices.Equal(read.Manifest.Excluded, []string{"sessions"}), "tables": len(read.Manifest.Tables) == len(archive.Manifest.Tables),
	} {
		if !same {
			differ = append(differ, name)
		}
	}
	if len(differ) > 0 {
		t.Fatalf("manifest fields changed: %v", differ)
	}
	for i, table := range read.Manifest.Tables {
		want := archive.Manifest.Tables[i]
		sum := sha256.Sum256(want.Data)
		if table.Name != want.Name || !slices.Equal(table.Columns, want.Columns) || table.Rows != want.Rows ||
			!bytes.Equal(table.Data, want.Data) || table.SHA256 != hex.EncodeToString(sum[:]) {
			t.Fatalf("table %d (%s) changed", i, want.Name)
		}
	}
}

// The real work factor, once: the file opens with the reference age
// implementation's scrypt identity, as `age -d` would.
func TestRealWorkFactorOpensWithAgeItself(t *testing.T) {
	data, err := backup.Encrypt(passphrase, sampleArchive())
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(data[:200], []byte(fmt.Sprintf(" %d\n", backup.WorkFactor))) {
		t.Fatal("new backups must use the documented work factor")
	}
	identity, err := age.NewScryptIdentity(passphrase)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := age.Decrypt(bytes.NewReader(data), identity)
	if err != nil {
		t.Fatal(err)
	}
	reader := tar.NewReader(plain)
	var names []string
	for {
		header, err := reader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, header.Name)
	}
	want := []string{"veilpost-backup/manifest.json", "veilpost-backup/master.key", "veilpost-backup/tables/001-users.copy", "veilpost-backup/tables/002-nodes.copy"}
	if !slices.Equal(names, want) {
		t.Fatalf("archive layout: %v", names)
	}
}

func TestWrongPassphraseIsReportedAsSuch(t *testing.T) {
	fastScrypt(t)
	data, err := backup.Encrypt(passphrase, sampleArchive())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := backup.Decrypt(bytes.NewReader(data), "another-test-passphrase"); !errors.Is(err, backup.ErrPassphrase) {
		t.Fatalf("got %v", err)
	}
}

func TestAlteredOrTruncatedFilesAreRefused(t *testing.T) {
	fastScrypt(t)
	data, err := backup.Encrypt(passphrase, sampleArchive())
	if err != nil {
		t.Fatal(err)
	}
	header := bytes.Index(data, []byte("\n---"))
	cases := map[string][]byte{
		"payload byte":   flip(data, len(data)-20),
		"header MAC":     flip(data, header+6),
		"truncated":      data[:len(data)-17],
		"no final chunk": data[:header+60],
		"empty":          {},
		"not age":        []byte("PGDMP this is not a backup"),
		"appended data":  append(slices.Clone(data), 0),
	}
	for name, file := range cases {
		if _, err := backup.Decrypt(bytes.NewReader(file), passphrase); !errors.Is(err, backup.ErrInvalid) {
			t.Errorf("%s: got %v, want ErrInvalid", name, err)
		}
	}
}

func flip(data []byte, at int) []byte {
	altered := slices.Clone(data)
	altered[at] ^= 0x01
	return altered
}

// pack builds an age file from raw tar entries, so tests can break the
// layout in ways Encrypt never would.
func pack(t *testing.T, logN int, entries ...entry) []byte {
	t.Helper()
	recipient, err := age.NewScryptRecipient(passphrase)
	if err != nil {
		t.Fatal(err)
	}
	recipient.SetWorkFactor(logN)
	var output bytes.Buffer
	encrypted, err := age.Encrypt(&output, recipient)
	if err != nil {
		t.Fatal(err)
	}
	writer := tar.NewWriter(encrypted)
	for _, e := range entries {
		header := &tar.Header{Typeflag: tar.TypeReg, Name: e.name, Mode: 0600, Size: int64(len(e.data)), PAXRecords: e.pax}
		if e.pax != nil {
			header.Format = tar.FormatPAX
		}
		if err := writer.WriteHeader(header); err != nil {
			t.Fatal(err)
		}
		writer.Write(e.data)
	}
	writer.Close()
	encrypted.Close()
	return output.Bytes()
}

type entry struct {
	name string
	data []byte
	pax  map[string]string
}

// packRaw builds an age file from raw tar bytes.
func packRaw(t *testing.T, archive []byte) []byte {
	t.Helper()
	recipient, err := age.NewScryptRecipient(passphrase)
	if err != nil {
		t.Fatal(err)
	}
	recipient.SetWorkFactor(10)
	var output bytes.Buffer
	encrypted, err := age.Encrypt(&output, recipient)
	if err != nil {
		t.Fatal(err)
	}
	encrypted.Write(archive)
	encrypted.Close()
	return output.Bytes()
}

func manifestJSON(t *testing.T, change func(map[string]any)) []byte {
	t.Helper()
	data := []byte("1\talice\n")
	sum := sha256.Sum256(data)
	manifest := map[string]any{
		"format": "veilpost-backup", "formatVersion": 1, "application": map[string]string{"version": "v", "commit": "c"},
		"schemaVersion": 1, "createdAt": "2026-11-29T12:00:00Z", "excluded": []string{},
		"tables": []map[string]any{{"name": "users", "columns": []string{"id", "username"}, "rows": 1, "sha256": hex.EncodeToString(sum[:])}},
	}
	if change != nil {
		change(manifest)
	}
	text, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	return text
}

func TestArchiveMustMatchItsManifestExactly(t *testing.T) {
	fastScrypt(t)
	key := make([]byte, backup.KeySize)
	users := entry{"veilpost-backup/tables/001-users.copy", []byte("1\talice\n"), nil}
	manifest := entry{"veilpost-backup/manifest.json", manifestJSON(t, nil), nil}
	master := entry{"veilpost-backup/master.key", key, nil}
	if _, err := backup.Decrypt(bytes.NewReader(pack(t, 10, manifest, master, users)), passphrase); err != nil {
		t.Fatalf("the well-formed archive must open: %v", err)
	}
	cases := map[string][]entry{
		"extra entry":       {manifest, master, users, {"veilpost-backup/tables/002-extra.copy", nil, nil}},
		"missing table":     {manifest, master},
		"key first":         {master, manifest, users},
		"short key":         {manifest, {"veilpost-backup/master.key", key[:16], nil}, users},
		"renamed table":     {manifest, master, {"veilpost-backup/tables/001-nodes.copy", users.data, nil}},
		"changed table":     {manifest, master, {users.name, []byte("1\tmallory\n"), nil}},
		"path outside":      {manifest, master, {"../users.copy", users.data, nil}},
		"unknown field":     {{manifest.name, manifestJSON(t, func(m map[string]any) { m["extra"] = true }), nil}, master, users},
		"other format":      {{manifest.name, manifestJSON(t, func(m map[string]any) { m["format"] = "pg_dump" }), nil}, master, users},
		"bad table name":    {{manifest.name, manifestJSON(t, func(m map[string]any) { m["tables"].([]map[string]any)[0]["name"] = "users; drop" }), nil}, master, users},
		"bad column":        {{manifest.name, manifestJSON(t, func(m map[string]any) { m["tables"].([]map[string]any)[0]["columns"] = []string{"id", `"x"`} }), nil}, master, users},
		"duplicate column":  {{manifest.name, manifestJSON(t, func(m map[string]any) { m["tables"].([]map[string]any)[0]["columns"] = []string{"id", "id"} }), nil}, master, users},
		"schema version 0":  {{manifest.name, manifestJSON(t, func(m map[string]any) { m["schemaVersion"] = 0 }), nil}, master, users},
		"excluded exported": {{manifest.name, manifestJSON(t, func(m map[string]any) { m["excluded"] = []string{"users"} }), nil}, master, users},
		"no excluded field": {{manifest.name, manifestJSON(t, func(m map[string]any) { delete(m, "excluded") }), nil}, master, users},
		"null application":  {{manifest.name, manifestJSON(t, func(m map[string]any) { m["application"] = nil }), nil}, master, users},
		"no commit":         {{manifest.name, manifestJSON(t, func(m map[string]any) { m["application"] = map[string]string{"version": "v"} }), nil}, master, users},
		"no table rows":     {{manifest.name, manifestJSON(t, func(m map[string]any) { delete(m["tables"].([]map[string]any)[0], "rows") }), nil}, master, users},
	}
	for name, entries := range cases {
		if _, err := backup.Decrypt(bytes.NewReader(pack(t, 10, entries...)), passphrase); !errors.Is(err, backup.ErrInvalid) {
			t.Errorf("%s: got %v, want ErrInvalid", name, err)
		}
	}
}

func TestNewerFormatIsReportedAsTooNew(t *testing.T) {
	fastScrypt(t)
	manifest := manifestJSON(t, func(m map[string]any) { m["formatVersion"] = 2; m["newField"] = "ignored" })
	file := pack(t, 10, entry{"veilpost-backup/manifest.json", manifest, nil})
	if _, err := backup.Decrypt(bytes.NewReader(file), passphrase); !errors.Is(err, backup.ErrTooNew) {
		t.Fatalf("got %v", err)
	}
}

func TestScryptWorkFactorIsCapped(t *testing.T) {
	fastScrypt(t)
	file := pack(t, 11, entry{"veilpost-backup/manifest.json", manifestJSON(t, nil), nil})
	if _, err := backup.Decrypt(bytes.NewReader(file), passphrase); !errors.Is(err, backup.ErrInvalid) {
		t.Fatalf("a work factor above the cap must be refused before scrypt runs: %v", err)
	}
}

func TestOnlyPassphraseFilesAreAccepted(t *testing.T) {
	fastScrypt(t)
	identity, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	encrypted, _ := age.Encrypt(&output, identity.Recipient())
	encrypted.Write([]byte("data"))
	encrypted.Close()
	if _, err := backup.Decrypt(&output, passphrase); !errors.Is(err, backup.ErrInvalid) {
		t.Fatalf("got %v", err)
	}
}

func TestSizeIsBoundedBothWays(t *testing.T) {
	fastScrypt(t)
	archive := sampleArchive()
	archive.Manifest.Tables[1].Data = make([]byte, backup.MaxSize)
	if _, err := backup.Encrypt(passphrase, archive); !errors.Is(err, backup.ErrTooLarge) {
		t.Fatalf("creating an oversized backup: %v", err)
	}
	// A file whose plaintext exceeds the limit is refused while reading.
	big := pack(t, 10, entry{"veilpost-backup/manifest.json", manifestJSON(t, nil), nil}, entry{"veilpost-backup/master.key", make([]byte, backup.KeySize), nil},
		entry{"veilpost-backup/tables/001-users.copy", make([]byte, backup.MaxSize), nil})
	if _, err := backup.Decrypt(bytes.NewReader(big), passphrase); !errors.Is(err, backup.ErrTooLarge) {
		t.Fatalf("reading an oversized backup: %v", err)
	}
}

// copyArchive is a well-formed archive with one users table holding data.
func copyArchive(t *testing.T, data []byte, rows int) []byte {
	t.Helper()
	sum := sha256.Sum256(data)
	manifest := manifestJSON(t, func(m map[string]any) {
		m["tables"].([]map[string]any)[0]["sha256"] = hex.EncodeToString(sum[:])
		m["tables"].([]map[string]any)[0]["rows"] = rows
	})
	return pack(t, 10, entry{"veilpost-backup/manifest.json", manifest, nil}, entry{"veilpost-backup/master.key", make([]byte, backup.KeySize), nil},
		entry{"veilpost-backup/tables/001-users.copy", data, nil})
}

func TestCopyFramingIsCheckedBeforeLoading(t *testing.T) {
	fastScrypt(t)
	if _, err := backup.Decrypt(bytes.NewReader(copyArchive(t, []byte("1\talice\n2\tbob\n"), 2)), passphrase); err != nil {
		t.Fatalf("two well-framed rows: %v", err)
	}
	cases := map[string]struct {
		data string
		rows int
	}{
		"end marker":         {"1\talice\n\\.\n", 2},
		"missing field":      {"1\n", 1},
		"extra field":        {"1\talice\tx\n", 1},
		"row count":          {"1\talice\n", 2},
		"no final newline":   {"1\talice", 1},
		"carriage return":    {"1\talice\r\n", 1},
		"NUL":                {"1\tal\x00ice\n", 1},
		"invalid UTF-8":      {"1\tal\xffice\n", 1},
		"data for zero rows": {"1\talice\n", 0},
	}
	for name, c := range cases {
		if _, err := backup.Decrypt(bytes.NewReader(copyArchive(t, []byte(c.data), c.rows)), passphrase); !errors.Is(err, backup.ErrInvalid) {
			t.Errorf("%s: got %v, want ErrInvalid", name, err)
		}
	}
}

func TestTarTrailerIsRequired(t *testing.T) {
	fastScrypt(t)
	whole := copyArchiveTar(t)
	if _, err := backup.Decrypt(bytes.NewReader(packRaw(t, whole)), passphrase); err != nil {
		t.Fatalf("the complete archive must open: %v", err)
	}
	for name, cut := range map[string]int{"no trailer": 1024, "one zero block": 512} {
		if _, err := backup.Decrypt(bytes.NewReader(packRaw(t, whole[:len(whole)-cut])), passphrase); !errors.Is(err, backup.ErrInvalid) {
			t.Errorf("%s: got %v, want ErrInvalid", name, err)
		}
	}
}

// copyArchiveTar is the tar of a minimal valid archive, trailer included.
func copyArchiveTar(t *testing.T) []byte {
	t.Helper()
	var archive bytes.Buffer
	writer := tar.NewWriter(&archive)
	data := []byte("1\talice\n")
	for _, e := range []entry{{"veilpost-backup/manifest.json", manifestJSON(t, nil), nil}, {"veilpost-backup/master.key", make([]byte, backup.KeySize), nil},
		{"veilpost-backup/tables/001-users.copy", data, nil}} {
		writer.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: e.name, Mode: 0600, Size: int64(len(e.data))})
		writer.Write(e.data)
	}
	writer.Close()
	return archive.Bytes()
}

// An entry that claims more than what is left of the budget is refused
// from its header, before anything is allocated for it.
func TestEntrySizesShareOneBudget(t *testing.T) {
	fastScrypt(t)
	var archive bytes.Buffer
	writer := tar.NewWriter(&archive)
	writer.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: "veilpost-backup/manifest.json", Mode: 0600, Size: int64(len(manifestJSON(t, nil)))})
	writer.Write(manifestJSON(t, nil))
	writer.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: "veilpost-backup/master.key", Mode: 0600, Size: backup.KeySize})
	writer.Write(make([]byte, backup.KeySize))
	// The header of a table entry whose size leaves the budget, with no
	// data behind it: only the header is read.
	writer.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: "veilpost-backup/tables/001-users.copy", Mode: 0600, Size: backup.MaxSize})
	header := archive.Bytes()
	if _, err := backup.Decrypt(bytes.NewReader(packRaw(t, header)), passphrase); !errors.Is(err, backup.ErrTooLarge) {
		t.Fatalf("got %v, want ErrTooLarge", err)
	}
}

// The tar writer drops GNU sparse records, so the test writes a harmless
// PAX record and swaps it for a sparse one of the same length.
func TestSparseEntriesAreRefused(t *testing.T) {
	fastScrypt(t)
	var archive bytes.Buffer
	writer := tar.NewWriter(&archive)
	data := []byte("1\talice\n")
	for _, e := range []entry{{"veilpost-backup/manifest.json", manifestJSON(t, nil), nil}, {"veilpost-backup/master.key", make([]byte, backup.KeySize), nil},
		{"veilpost-backup/tables/001-users.copy", data, map[string]string{"comment": "0000000"}}} {
		header := &tar.Header{Typeflag: tar.TypeReg, Name: e.name, Mode: 0600, Size: int64(len(e.data)), PAXRecords: e.pax, Format: tar.FormatPAX}
		if err := writer.WriteHeader(header); err != nil {
			t.Fatal(err)
		}
		writer.Write(e.data)
	}
	writer.Close()
	if _, err := backup.Decrypt(bytes.NewReader(packRaw(t, archive.Bytes())), passphrase); err != nil {
		t.Fatalf("an ordinary PAX record must be accepted: %v", err)
	}
	sparse := bytes.Replace(archive.Bytes(), []byte("comment=0000000"), []byte("GNU.sparse.x=00"), 1)
	if bytes.Equal(sparse, archive.Bytes()) {
		t.Fatal("the PAX record was not written")
	}
	if _, err := backup.Decrypt(bytes.NewReader(packRaw(t, sparse)), passphrase); !errors.Is(err, backup.ErrInvalid) {
		t.Fatalf("got %v, want ErrInvalid", err)
	}
}
