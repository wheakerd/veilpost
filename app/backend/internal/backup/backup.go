// Package backup reads and writes the console backup file: a tar archive
// (manifest, master.key, and one PostgreSQL COPY text file per table)
// encrypted as one stream with an age passphrase (scrypt). It knows nothing
// about the database; internal/auth exports and restores the tables.
//
// Layout of the tar inside the age stream, format version 1:
//
//	veilpost-backup/manifest.json         the manifest, always first
//	veilpost-backup/master.key            the 32-byte key, second
//	veilpost-backup/tables/NNN-name.copy  one per manifest table, in order
//
// Nothing else may appear. Reading requires the archive to match its
// manifest exactly, including every table's SHA-256 sum, and reads the age
// stream to its end, so a truncated or altered file is rejected.
package backup

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"filippo.io/age"
)

const (
	// Format names the file in its manifest.
	Format = "veilpost-backup"
	// FormatVersion is the archive layout this build writes and the newest
	// it reads.
	FormatVersion = 1
	// MaxSize bounds an encrypted backup: creating a larger one is refused,
	// so every backup the console makes can also be restored.
	MaxSize = 64 << 20
	// MaxFileSize bounds the encrypted file of a restore: MaxSize of
	// plaintext plus age's header and 16 bytes per 64 KiB chunk, rounded up.
	MaxFileSize = MaxSize + 64<<10
	// WorkFactor is the scrypt work factor (log2 N) of new backups and the
	// largest one accepted when reading, so a file cannot demand more memory
	// than the console's own backups (256 MiB).
	WorkFactor = 18
	// KeySize is the length of master.key.
	KeySize = 32

	prefix       = "veilpost-backup/"
	manifestName = prefix + "manifest.json"
	keyName      = prefix + "master.key"
	maxManifest  = 1 << 20
)

var (
	// ErrPassphrase reports a passphrase that does not open the file.
	ErrPassphrase = errors.New("backup: wrong passphrase")
	// ErrInvalid reports a file that is not a readable console backup:
	// not age, not passphrase-encrypted, altered, truncated, or not matching
	// its manifest.
	ErrInvalid = errors.New("backup: invalid file")
	// ErrTooNew reports a format version newer than this build reads.
	ErrTooNew = errors.New("backup: made by a newer version")
	// ErrTooLarge reports a backup larger than MaxSize.
	ErrTooLarge = errors.New("backup: too large")
)

// Application identifies the build that made a backup.
type Application struct {
	Version string `json:"version"`
	Commit  string `json:"commit"`
}

// Table is one exported table: its columns in COPY order, its row count,
// and the SHA-256 sum of its COPY text. Data holds the COPY text itself.
type Table struct {
	Name    string   `json:"name"`
	Columns []string `json:"columns"`
	Rows    int64    `json:"rows"`
	SHA256  string   `json:"sha256"`
	Data    []byte   `json:"-"`
}

// Manifest describes a backup. Tables are in foreign-key order; Excluded
// names the tables the backup deliberately leaves out.
type Manifest struct {
	Format        string      `json:"format"`
	FormatVersion int         `json:"formatVersion"`
	Application   Application `json:"application"`
	SchemaVersion int         `json:"schemaVersion"`
	CreatedAt     time.Time   `json:"createdAt"`
	Tables        []Table     `json:"tables"`
	Excluded      []string    `json:"excluded"`
}

// Archive is a decrypted backup.
type Archive struct {
	Manifest Manifest
	Key      []byte
}

// workFactor is WorkFactor except in tests (SetWorkFactor).
var workFactor atomic.Int32

func init() { workFactor.Store(WorkFactor) }

var identifier = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}$`)

// Encrypt writes archive as an age file encrypted with passphrase. It fills
// in the format, the format version and every table's SHA-256 sum, and
// returns ErrTooLarge when the result would exceed MaxSize.
func Encrypt(passphrase string, archive Archive) ([]byte, error) {
	manifest := archive.Manifest
	manifest.Format, manifest.FormatVersion = Format, FormatVersion
	manifest.CreatedAt = manifest.CreatedAt.UTC().Truncate(time.Second)
	manifest.Tables = slices.Clone(manifest.Tables)
	for i := range manifest.Tables {
		sum := sha256.Sum256(manifest.Tables[i].Data)
		manifest.Tables[i].SHA256 = hex.EncodeToString(sum[:])
	}
	if manifest.Excluded == nil {
		manifest.Excluded = []string{}
	}
	if err := manifest.validate(); err != nil {
		return nil, err
	}
	if len(archive.Key) != KeySize {
		return nil, errors.New("backup: master.key must be 32 bytes")
	}
	text, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return nil, err
	}
	recipient, err := age.NewScryptRecipient(passphrase)
	if err != nil {
		return nil, err
	}
	recipient.SetWorkFactor(int(workFactor.Load()))
	var output bytes.Buffer
	limited := &limitWriter{w: &output, left: MaxSize}
	encrypted, err := age.Encrypt(limited, recipient)
	if err != nil {
		return nil, err
	}
	archiveWriter := tar.NewWriter(encrypted)
	add := func(name string, data []byte) error {
		header := &tar.Header{Typeflag: tar.TypeReg, Name: name, Mode: 0600, Size: int64(len(data)), ModTime: manifest.CreatedAt, Format: tar.FormatPAX}
		if err := archiveWriter.WriteHeader(header); err != nil {
			return err
		}
		_, err := archiveWriter.Write(data)
		return err
	}
	if err = add(manifestName, append(text, '\n')); err == nil {
		err = add(keyName, archive.Key)
	}
	for i, table := range manifest.Tables {
		if err != nil {
			break
		}
		err = add(tableName(i, table.Name), table.Data)
	}
	if err == nil {
		err = archiveWriter.Close()
	}
	if err == nil {
		err = encrypted.Close()
	}
	if limited.exceeded {
		return nil, ErrTooLarge
	}
	if err != nil {
		return nil, err
	}
	return output.Bytes(), nil
}

func tableName(index int, name string) string {
	return fmt.Sprintf("%stables/%03d-%s.copy", prefix, index+1, name)
}

// Decrypt reads an age file encrypted with passphrase and returns its
// verified archive. It reads at most MaxSize bytes of plaintext and reads
// the stream to its end, so the final age chunk is authenticated.
func Decrypt(source io.Reader, passphrase string) (Archive, error) {
	identity, err := age.NewScryptIdentity(passphrase)
	if err != nil {
		return Archive{}, ErrPassphrase
	}
	identity.SetMaxWorkFactor(int(workFactor.Load()))
	plain, err := age.Decrypt(source, identity)
	if err != nil {
		var noMatch *age.NoIdentityMatchError
		if errors.As(err, &noMatch) && slices.Contains(noMatch.StanzaTypes, "scrypt") {
			return Archive{}, ErrPassphrase
		}
		if errors.Is(err, ErrTooLarge) {
			return Archive{}, ErrTooLarge
		}
		return Archive{}, ErrInvalid
	}
	limited := &limitReader{r: plain, left: MaxSize}
	archive, err := read(limited)
	if err == nil {
		// Whatever follows the tar's end marker must be zero padding, and
		// reading it to the end authenticates the last age chunk.
		var rest [4096]byte
		for err == nil {
			var n int
			n, err = limited.Read(rest[:])
			if slices.ContainsFunc(rest[:n], func(b byte) bool { return b != 0 }) {
				err = ErrInvalid
			}
		}
		if err == io.EOF {
			err = nil
		}
	}
	if err != nil {
		switch {
		case errors.Is(err, ErrTooLarge) || limited.exceeded:
			return Archive{}, ErrTooLarge
		case errors.Is(err, ErrTooNew):
			return Archive{}, ErrTooNew
		default:
			return Archive{}, ErrInvalid
		}
	}
	return archive, nil
}

func read(source io.Reader) (Archive, error) {
	counter := &countingReader{r: source}
	archive := tar.NewReader(counter)
	// One budget for the logical size of every entry, charged before any
	// allocation, so no entry can claim memory the limit does not allow.
	budget := int64(MaxSize)
	var end int64
	next := func(name string, limit int64) ([]byte, error) {
		header, err := archive.Next()
		if err != nil {
			return nil, ErrInvalid
		}
		if header.Typeflag != tar.TypeReg || header.Name != name || header.Size < 0 || header.Size > limit || sparse(header) {
			return nil, ErrInvalid
		}
		if header.Size > budget {
			return nil, ErrTooLarge
		}
		budget -= header.Size
		data := make([]byte, header.Size)
		if _, err := io.ReadFull(archive, data); err != nil {
			return nil, err
		}
		end = (counter.n + 511) / 512 * 512
		return data, nil
	}
	text, err := next(manifestName, maxManifest)
	if err != nil {
		return Archive{}, err
	}
	manifest, err := parseManifest(text)
	if err != nil {
		return Archive{}, err
	}
	key, err := next(keyName, KeySize)
	if err != nil {
		return Archive{}, err
	}
	if len(key) != KeySize {
		return Archive{}, ErrInvalid
	}
	for i := range manifest.Tables {
		table := &manifest.Tables[i]
		if table.Data, err = next(tableName(i, table.Name), MaxSize); err != nil {
			return Archive{}, err
		}
		sum := sha256.Sum256(table.Data)
		if hex.EncodeToString(sum[:]) != table.SHA256 || !ValidCopy(table.Data, len(table.Columns), table.Rows) {
			return Archive{}, ErrInvalid
		}
	}
	// The archive ends with the full trailer of two zero blocks right after
	// the last entry.
	if _, err := archive.Next(); err != io.EOF || counter.n != end+1024 {
		return Archive{}, ErrInvalid
	}
	return Archive{Manifest: manifest, Key: key}, nil
}

// sparse reports a GNU or PAX sparse entry, whose logical size differs from
// the bytes stored.
func sparse(header *tar.Header) bool {
	if header.Typeflag == tar.TypeGNUSparse {
		return true
	}
	for key := range header.PAXRecords {
		if strings.HasPrefix(key, "GNU.sparse.") {
			return true
		}
	}
	return false
}

// ValidCopy checks the framing of PostgreSQL COPY text: exactly rows lines,
// each ending in a newline and holding columns tab-separated fields, valid
// UTF-8 without NUL or carriage return, and no in-band end marker (\.).
// The database checks the values themselves.
func ValidCopy(data []byte, columns int, rows int64) bool {
	if len(data) == 0 {
		return rows == 0
	}
	if data[len(data)-1] != '\n' || !utf8.Valid(data) || bytes.ContainsAny(data, "\x00\r") {
		return false
	}
	lines := bytes.Split(data[:len(data)-1], []byte{'\n'})
	if int64(len(lines)) != rows {
		return false
	}
	for _, line := range lines {
		if bytes.Equal(line, []byte(`\.`)) || bytes.Count(line, []byte{'\t'}) != columns-1 {
			return false
		}
	}
	return true
}

// parseManifest reads the format version first, so a newer layout is
// reported as too new rather than as invalid, then requires every field
// and decodes strictly.
func parseManifest(text []byte) (Manifest, error) {
	var head struct {
		Format        string `json:"format"`
		FormatVersion int    `json:"formatVersion"`
	}
	if json.Unmarshal(text, &head) != nil || head.Format != Format || head.FormatVersion < 1 {
		return Manifest{}, ErrInvalid
	}
	if head.FormatVersion > FormatVersion {
		return Manifest{}, ErrTooNew
	}
	if !hasFields(text) {
		return Manifest{}, ErrInvalid
	}
	var manifest Manifest
	decoder := json.NewDecoder(bytes.NewReader(text))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&manifest) != nil || decoder.Decode(&struct{}{}) != io.EOF {
		return Manifest{}, ErrInvalid
	}
	if err := manifest.validate(); err != nil {
		return Manifest{}, ErrInvalid
	}
	return manifest, nil
}

// hasFields requires every manifest field to be present, so a missing one
// is never read as its zero value.
func hasFields(text []byte) bool {
	var top map[string]json.RawMessage
	if json.Unmarshal(text, &top) != nil || !present(top, "format", "formatVersion", "application", "schemaVersion", "createdAt", "tables", "excluded") {
		return false
	}
	var application map[string]json.RawMessage
	if json.Unmarshal(top["application"], &application) != nil || !present(application, "version", "commit") {
		return false
	}
	var tables []map[string]json.RawMessage
	if json.Unmarshal(top["tables"], &tables) != nil {
		return false
	}
	for _, table := range tables {
		if !present(table, "name", "columns", "rows", "sha256") {
			return false
		}
	}
	return true
}

func present(object map[string]json.RawMessage, keys ...string) bool {
	for _, key := range keys {
		if value, ok := object[key]; !ok || string(value) == "null" {
			return false
		}
	}
	return true
}

type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(data []byte) (int, error) {
	n, err := c.r.Read(data)
	c.n += int64(n)
	return n, err
}

func (m Manifest) validate() error {
	if m.Format != Format || m.FormatVersion != FormatVersion || m.SchemaVersion < 1 || m.CreatedAt.IsZero() ||
		len(m.Application.Version) > 128 || len(m.Application.Commit) > 128 || len(m.Tables) == 0 || len(m.Tables) > 999 {
		return errors.New("backup: invalid manifest")
	}
	seen := map[string]bool{}
	for _, table := range m.Tables {
		if !identifier.MatchString(table.Name) || seen[table.Name] || table.Rows < 0 || len(table.Columns) == 0 || len(table.SHA256) != 64 {
			return errors.New("backup: invalid manifest table")
		}
		seen[table.Name] = true
		columns := map[string]bool{}
		for _, column := range table.Columns {
			if !identifier.MatchString(column) || columns[column] {
				return errors.New("backup: invalid manifest column")
			}
			columns[column] = true
		}
	}
	for _, name := range m.Excluded {
		if !identifier.MatchString(name) || seen[name] {
			return errors.New("backup: invalid excluded table")
		}
		seen[name] = true
	}
	return nil
}

type limitWriter struct {
	w        io.Writer
	left     int64
	exceeded bool
}

func (l *limitWriter) Write(data []byte) (int, error) {
	if int64(len(data)) > l.left {
		l.exceeded = true
		return 0, ErrTooLarge
	}
	l.left -= int64(len(data))
	return l.w.Write(data)
}

type limitReader struct {
	r        io.Reader
	left     int64
	exceeded bool
}

func (l *limitReader) Read(data []byte) (int, error) {
	if l.left <= 0 {
		// One more byte decides between the end and an oversized stream.
		var probe [1]byte
		if n, err := l.r.Read(probe[:]); n > 0 {
			l.exceeded = true
			return 0, ErrTooLarge
		} else {
			return 0, err
		}
	}
	if int64(len(data)) > l.left {
		data = data[:l.left]
	}
	n, err := l.r.Read(data)
	l.left -= int64(n)
	return n, err
}
