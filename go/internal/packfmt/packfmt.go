// Package packfmt — the ctx-pack/1 format and its verifier.
//
// A pack is a directory, not an archive: pack.json plus blocks/<id>.md, each
// block a Markdown file with a strict flat frontmatter, and optionally
// links.jsonl. The format is the contract between export (which writes it) and
// import (which reads it); this package is the ONE implementation both sides
// use, so the two can never drift apart.
//
// A block's id is its UUID on the source, and the file is named by that id
// alone. The order of the blocks lives in pack.json and nowhere else, so a
// block keeps its file name from one export to the next and a pack in git
// diffs as one file per changed block.
//
// The frontmatter parser is deliberately NOT a YAML library. It accepts a flat
// grammar only — "key: value" lines, "key: [a, b]" lists and the one line
// "metadata: {…}" whose value is JSON and is read by a JSON decoder — and refuses
// anything else: nesting, anchors, aliases, tags (!!str), multi-line scalars,
// duplicate keys, unknown keys, keys with spaces, control characters. That is
// the whole point of a strict format, and it removes an entire attack class
// (alias bombs, billion-laughs, implicit typing surprises) instead of
// configuring a parser to be safe.
package packfmt

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// FormatV1 is the only format string this package understands.
const FormatV1 = "ctx-pack/1"

const (
	// MaxNameLen is the pack-name limit. An import writes by default into the
	// scope "<tenant-slug>:pack-<name>" and scopes follow a 24-character rule,
	// so a longer name could never be registered as that scope.
	MaxNameLen = 19
	// MaxVersion is the highest version a pack may carry: the version is
	// stored as a 32-bit integer on the importing side.
	MaxVersion = 1<<31 - 1
	// maxLinkFindings bounds the findings one links.jsonl can produce.
	maxLinkFindings = 50
	// maxDreamVersion is the range of the column (a 16-bit integer).
	maxDreamVersion = 1<<15 - 1
)

const (
	manifestFile = "pack.json"
	linksFile    = "links.jsonl"
	blocksDir    = "blocks"
	uuidPattern  = `[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`
)

var (
	// nameRe is the pack name grammar (lowercase, no leading/trailing hyphen).
	nameRe = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,17}[a-z0-9])?$`)
	uuidRe = regexp.MustCompile(`^` + uuidPattern + `$`)
	// fileRe captures the id: blocks/<id>.md.
	fileRe  = regexp.MustCompile(`^blocks/(` + uuidPattern + `)\.md$`)
	hex64Re = regexp.MustCompile(`^[0-9a-f]{64}$`)
	isoRe   = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z$`)
	keyRe   = regexp.MustCompile(`^[a-z]+(?:_[a-z]+)*$`)
	// stampRe is the one spelling of a block's time: UTC, and a fraction of
	// up to six digits that does not end in 0 (so 1.5 s has one form).
	stampRe = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(?:\.[0-9]{0,5}[1-9])?Z$`)
	// typeRe is the store's rule for a type name (blocktype.nameFormat).
	typeRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,49}$`)
	// classRe is the store's rule for a structural link class
	// (blocktype: structural_link_classes).
	classRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,49}$`)
)

// The two kinds of link, after the two tables that hold them.
const (
	KindDream      = "dream"
	KindStructural = "structural"
)

// dreamRelationships are the relationship names of dream links: the table
// takes no other. A structural link may not carry one of them as its class:
// the store refuses that, because a class filter could then not tell the two
// kinds apart.
var dreamRelationships = map[string]bool{
	"topical": true, "factual": true, "causal": true, "recurrent": true, "supersedes": true,
}

// localMetadataKeys are the metadata keys, beside every guard_ key, that mean
// something on the instance that wrote them and nowhere else: the guard's
// verdict and queue mark, the classify rule is_meta, the trail of the
// sensitivity audit and the provenance of a derived block. An instance writes
// them itself; a pack that carried them would hand a foreign verdict to the
// importer.
var localMetadataKeys = map[string]bool{
	"is_meta": true, "sensitivity_audit": true, "sensitivity_detector": true, "provenance": true,
}

// LocalMetadataKey reports whether a top-level metadata key of a block stays
// on its instance. An export leaves such a key out and the verifier refuses a
// pack that carries one.
func LocalMetadataKey(key string) bool {
	return strings.HasPrefix(key, "guard_") || localMetadataKeys[key]
}

// Limits are the bounds a caller sets on the reader. They are not part of the
// format: a pack of any size is a valid pack, and a caller that takes packs
// from strangers decides how much it is willing to read.
type Limits struct {
	// FileBytes is the most the verifier reads of any one file: pack.json,
	// links.jsonl and each block file; 0 means no bound. The format itself
	// has no cap on the number of blocks or links nor on the size of a file:
	// a backup of a whole instance is one pack, and what a write path takes
	// is for the import to say.
	//
	// Without a bound the files are still read as streams, and the first NUL
	// or raw control byte that cannot belong to one ends its read, so a
	// sparse file costs one read whatever size it claims. What is held grows
	// with what was read: the manifest's entries, one entry per link kept,
	// one block file at a time. One value is held whole, though: a single
	// string of pack.json or a single line of links.jsonl of real text takes
	// several times its size in memory (measured about six and eight times),
	// and so does a block file (about three times its content, about four
	// times a title, about seven times a single metadata line); only a bound
	// limits that.
	FileBytes int64
}

// levels are the sensitivity levels in rising order.
var levels = []string{"public", "internal", "personal", "credentials"}

// levelRank is the position of a level in levels, -1 for anything else.
func levelRank(level string) int {
	for i, l := range levels {
		if l == level {
			return i
		}
	}
	return -1
}

// reserved names are refused in v1 so a later version can introduce them
// without re-interpreting existing packs.
var reserved = map[string]bool{
	"blobs":    true,
	"pack.sig": true,
}

// allowedTopLevel are the entries a pack may carry beside blocks/: pack.json,
// the optional links.jsonl, and two files for the human reader. An entry whose
// name starts with a dot (.git, .gitignore, .github) is not part of the pack
// and is skipped unread, so a pack can be the root of a git repository.
var allowedTopLevel = map[string]bool{
	manifestFile: true,
	linksFile:    true,
	"README.md":  true,
	"LICENSE":    true,
}

// manifestKeys and entryKeys are the exact keys of pack.json and of one entry
// of its blocks array. encoding/json matches a key in any letter case, so
// "Name" would set name for this reader and nothing for a reader that matches
// exactly; the verifier therefore compares the keys itself.
var (
	manifestKeys = map[string]bool{
		"format": true, "pack_id": true, "source": true, "name": true, "version": true,
		"title": true, "description": true, "license": true, "ceiling": true,
		"generated_by": true, "ctx_version": true, "generated_at": true, "links_sha256": true,
		"manifest_sha256": true, "signature": true, "blocks": true,
	}
	entryKeys = map[string]bool{"file": true, "sha256": true}
	linkKeys  = map[string]bool{
		"kind": true, "source": true, "target": true, "relationship": true,
		"confidence": true, "raw_confidence": true, "pinned": true, "rationale": true,
		"dream_version": true, "origin": true, "metadata": true, "created_at": true,
	}
)

// ManifestEntry is one block of pack.json's blocks array. The position in the
// array is the block's position in the pack.
type ManifestEntry struct {
	File   string `json:"file"`
	SHA256 string `json:"sha256"`
}

// Manifest is pack.json. Block metadata deliberately does NOT live here — it
// lives in each block's frontmatter, so one fact has exactly one home.
type Manifest struct {
	Format string `json:"format"`
	// PackID is the identity of the pack. The source fixes it and writes the
	// same id into every export of the pack; a target binds to it, and Name is
	// a label. Two sources with the same name are two packs.
	PackID string `json:"pack_id"`
	// Source names the exporting instance by a stable pseudonym that only
	// this instance can recompute, so it recognises its own pack on the way
	// back. It is not the instance id.
	Source      string `json:"source"`
	Name        string `json:"name"`
	Version     int    `json:"version"`
	Title       string `json:"title"`
	Description string `json:"description,omitempty"`
	License     string `json:"license"`
	// Ceiling is the highest sensitivity level the export admitted.
	Ceiling     string `json:"ceiling"`
	GeneratedBy string `json:"generated_by"`
	// CtxVersion is the version of the ctx that wrote the pack, as that build
	// names itself. It is there for people: how a pack is read is decided by
	// Format alone.
	CtxVersion  string `json:"ctx_version"`
	GeneratedAt string `json:"generated_at"`
	// LinksSHA256 is the SHA-256 of links.jsonl; set exactly when the pack
	// carries that file.
	LinksSHA256    string `json:"links_sha256,omitempty"`
	ManifestSHA256 string `json:"manifest_sha256"`
	// Signature is reserved. ctx-pack/1 defines the bytes a signature covers
	// (CanonicalManifest) and not yet its form; a verifier that meets one
	// reports it as present and unchecked.
	Signature json.RawMessage `json:"signature,omitempty"`
	Blocks    []ManifestEntry `json:"blocks"`
}

// Link is one line of links.jsonl: a directed link between two blocks, at
// least one of them in the pack. A link whose other end is not in the pack
// travels with it, so that a later pack bringing that block completes it.
//
// Kind names the table the link lives in, and every column of that table but
// the scope, which the import chooses, has a key, so that a link exported and imported again is the same link. A dream
// link is one per ordered pair; a structural link is one per ordered pair and
// class, and Relationship is its class. What an importer does with Pinned or
// Origin from a foreign pack is its own rule.
type Link struct {
	Kind         string `json:"kind"`
	Source       string `json:"source"`
	Target       string `json:"target"`
	Relationship string `json:"relationship"`
	// Dream links only. Confidence is the stored confidence, RawConfidence
	// the value before calibration.
	Confidence    *float64 `json:"confidence,omitempty"`
	RawConfidence *float64 `json:"raw_confidence,omitempty"`
	Pinned        *bool    `json:"pinned,omitempty"`
	Rationale     *string  `json:"rationale,omitempty"`
	DreamVersion  *int     `json:"dream_version,omitempty"`
	// Structural links only: who wrote the link (forge-sync, manual, system).
	Origin *string `json:"origin,omitempty"`
	// Both kinds.
	Metadata  json.RawMessage `json:"metadata,omitempty"`
	CreatedAt *string         `json:"created_at,omitempty"`
}

// Finding is one refusal. Code is stable and machine-readable, Detail is for
// the human reading the report.
type Finding struct {
	Code   string `json:"code"`
	File   string `json:"file,omitempty"`
	Detail string `json:"detail"`
}

func (f Finding) String() string {
	if f.File == "" {
		return f.Code + ": " + f.Detail
	}
	return f.File + ": " + f.Code + ": " + f.Detail
}

// Report is the verifier's answer. OK() is the only exit signal callers need.
type Report struct {
	Format  string `json:"format"`
	PackID  string `json:"pack_id"`
	Name    string `json:"name"`
	Version int    `json:"version"`
	Blocks  int    `json:"blocks"`
	Links   int    `json:"links"`
	// SignatureUnchecked is true when pack.json carries a signature. This
	// version cannot check one, and it is not a finding.
	SignatureUnchecked bool      `json:"signature_unchecked"`
	Findings           []Finding `json:"findings"`
}

// OK reports whether the pack is consistent.
func (r Report) OK() bool { return len(r.Findings) == 0 }

// canonicalManifest is the field list and the field order of the canonical
// form. manifest_sha256 and signature are not part of it: the first is the
// hash of this form, the second covers it.
type canonicalManifest struct {
	Format      string          `json:"format"`
	PackID      string          `json:"pack_id"`
	Source      string          `json:"source"`
	Name        string          `json:"name"`
	Version     int             `json:"version"`
	Title       string          `json:"title"`
	Description string          `json:"description"`
	License     string          `json:"license"`
	Ceiling     string          `json:"ceiling"`
	GeneratedBy string          `json:"generated_by"`
	CtxVersion  string          `json:"ctx_version"`
	GeneratedAt string          `json:"generated_at"`
	LinksSHA256 string          `json:"links_sha256"`
	Blocks      []ManifestEntry `json:"blocks"`
}

// CanonicalManifest is the byte form of a manifest that manifest_sha256 is the
// hash of and that a signature covers: one compact JSON object with every
// field of pack.json except manifest_sha256 and signature, in the order of
// canonicalManifest, absent fields as empty strings, an empty block list as
// [], and no trailing newline. It does not depend on how pack.json itself is
// laid out.
//
// A string is written as UTF-8 between double quotes with exactly two escapes,
// \" and \\. Nothing else is ever escaped, because the text of a valid
// manifest holds none of the characters JSON encoders disagree about
// (validateManifest refuses controls, U+2028, U+2029 and U+FFFD), so every
// encoder that leaves non-ASCII text as it is writes the same bytes. For a
// manifest that breaks that rule the form is still defined, as Go writes it,
// and the manifest is refused for the rule it breaks.
func CanonicalManifest(man Manifest) ([]byte, error) {
	blocks := man.Blocks
	if blocks == nil {
		blocks = []ManifestEntry{}
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(canonicalManifest{
		Format: man.Format, PackID: man.PackID, Source: man.Source, Name: man.Name,
		Version: man.Version, Title: man.Title, Description: man.Description,
		License: man.License, Ceiling: man.Ceiling, GeneratedBy: man.GeneratedBy,
		CtxVersion: man.CtxVersion, GeneratedAt: man.GeneratedAt, LinksSHA256: man.LinksSHA256,
		Blocks: blocks,
	}); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// ManifestHash is the SHA-256 over CanonicalManifest, as lowercase hex. It is
// what pack.json's manifest_sha256 carries: one value that changes with the
// identity, the version, the ceiling, the block list or the links.
func ManifestHash(man Manifest) (string, error) {
	b, err := CanonicalManifest(man)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

// Verify checks a pack directory; fsys is usually os.DirFS(dir). Findings are
// sorted for deterministic output.
//
// An error means the pack could not be judged (no pack.json, an I/O error); a
// pack that was judged and found wrong is a report with findings. A recovered
// panic becomes a finding, never a process death: input bytes are untrusted,
// and an exit code 2 that means "findings" must not also mean "crashed".
//
// The verifier opens regular files only: a symlink, a FIFO or a device is
// judged by its directory entry and not opened. That holds as long as nobody
// rewrites the directory while the check runs; an entry swapped for a FIFO
// between the listing and the read is opened as what it has become.
func Verify(fsys fs.FS, lim Limits) (rep Report, err error) {
	rep = Report{Format: FormatV1}
	defer func() {
		if r := recover(); r != nil {
			rep.Findings = append(rep.Findings, Finding{Code: "internal_error",
				Detail: fmt.Sprintf("the verifier recovered from a panic: %v", r)})
			rep = finish(rep)
			err = nil
		}
	}()

	top, readErr := fs.ReadDir(fsys, ".")
	if readErr != nil {
		return rep, fmt.Errorf("read pack directory: %w", readErr)
	}
	man, findings, fatal, loadErr := loadManifest(fsys, top, lim)
	rep.Findings = append(rep.Findings, findings...)
	if loadErr != nil {
		return rep, loadErr
	}
	if fatal {
		// A manifest that could not be read or decoded says nothing about the
		// blocks; judging them anyway would invent findings about fields that
		// were never read.
		return finish(rep), nil
	}
	rep.PackID = man.PackID
	rep.Name = man.Name
	rep.Version = man.Version
	rep.Blocks = len(man.Blocks)
	rep.SignatureUnchecked = len(man.Signature) > 0
	rep.Findings = append(rep.Findings, validateManifest(man)...)

	layout, layoutFindings, layoutErr := readLayout(fsys, top)
	rep.Findings = append(rep.Findings, layoutFindings...)
	if layoutErr != nil {
		return rep, layoutErr
	}
	ids, blockFindings, blockErr := validateBlocks(fsys, man, layout, lim)
	rep.Findings = append(rep.Findings, blockFindings...)
	if blockErr != nil {
		return rep, blockErr
	}
	links, linkFindings, linkErr := validateLinks(fsys, man, layout, ids, lim)
	rep.Links = links
	rep.Findings = append(rep.Findings, linkFindings...)
	if linkErr != nil {
		return rep, linkErr
	}
	return finish(rep), nil
}

// entryKind says what a directory entry is without opening it.
type entryKind int

const (
	kindRegular entryKind = iota
	kindSymlink
	kindOther // a directory where a file belongs, a FIFO, a device, a socket
)

func kindOf(d fs.DirEntry) entryKind {
	switch {
	case d.Type()&fs.ModeSymlink != 0:
		return kindSymlink
	case d.Type().IsRegular():
		return kindRegular
	default:
		return kindOther
	}
}

// refusal is the finding for an entry that is not a regular file.
func refusal(path string, kind entryKind) Finding {
	if kind == kindSymlink {
		return Finding{Code: "symlink_refused", File: path,
			Detail: "a symlink can carry a file from outside the pack — ctx-pack/1 carries regular files only"}
	}
	return Finding{Code: "not_regular_file", File: path,
		Detail: "a pack carries regular files only — a directory, FIFO, device or socket is not a block"}
}

// readBlock reads a block file as a stream. tooLarge is true when the file
// holds more than the caller's bound (0: none), nul when it carries a NUL
// byte; the read ends there and the bytes are not returned. A block file may
// hold no NUL anywhere, so a sparse file ends at its first chunk.
func readBlock(fsys fs.FS, name string, limit int64) (data []byte, tooLarge, nul bool, err error) {
	f, err := fsys.Open(name)
	if err != nil {
		return nil, false, false, err
	}
	chunk := make([]byte, 64<<10)
	for err == nil && !tooLarge && !nul {
		p := chunk
		if limit > 0 {
			// Compared before the one byte is added: at the largest bound
			// the sum would overflow.
			if left := limit - int64(len(data)); int64(len(p))-1 > left {
				p = p[:left+1]
			}
		}
		var n int
		n, err = f.Read(p)
		nul = bytes.IndexByte(p[:n], 0) >= 0
		data = append(data, p[:n]...)
		tooLarge = limit > 0 && int64(len(data)) > limit
	}
	if errors.Is(err, io.EOF) {
		err = nil
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil || tooLarge || nul {
		return nil, tooLarge, nul, err
	}
	return data, false, false, nil
}

// source is the reader the two unbounded files are read through. It counts
// the bytes against the caller's bound, checks that they are UTF-8 (which
// encoding/json would not: it reads a wrong byte as U+FFFD and says nothing)
// and keeps apart why a read ended.
type source struct {
	r     io.Reader
	limit int64 // 0: no bound
	n     int64
	// carry holds the first bytes of a character the last read cut in two.
	carry    []byte
	tooLarge bool
	notUTF8  bool
	ioErr    error
}

// errSourceStop ends a read the source refuses; the reason is in its fields.
var errSourceStop = errors.New("packfmt: read refused")

func (s *source) Read(p []byte) (int, error) {
	if s.tooLarge || s.notUTF8 {
		return 0, errSourceStop
	}
	// Never ask for more than the budget and the one byte that shows the
	// file is longer.
	if s.limit > 0 {
		// Compared before the one byte is added: at the largest bound the
		// sum would overflow.
		if left := s.limit - s.n; int64(len(p))-1 > left {
			p = p[:left+1]
		}
	}
	n, err := s.r.Read(p)
	s.n += int64(n)
	if s.limit > 0 && s.n > s.limit {
		s.tooLarge = true
		return 0, errSourceStop
	}
	if n > 0 && !s.text(p[:n]) {
		s.notUTF8 = true
		return 0, errSourceStop
	}
	switch {
	case err == nil:
		return n, nil
	case !errors.Is(err, io.EOF):
		s.ioErr = err
		return 0, errSourceStop
	case len(s.carry) > 0:
		s.notUTF8 = true
		return 0, errSourceStop
	}
	return n, io.EOF
}

// text reports whether carry plus chunk is UTF-8 up to a character the chunk
// may have cut, and keeps that cut character's bytes for the next read.
func (s *source) text(chunk []byte) bool {
	data := chunk
	if len(s.carry) > 0 {
		data = append(append([]byte{}, s.carry...), chunk...)
		s.carry = nil
	}
	if utf8.Valid(data) {
		return true
	}
	for i := 1; i < utf8.UTFMax && i <= len(data); i++ {
		tail := data[len(data)-i:]
		if !utf8.RuneStart(tail[0]) {
			continue
		}
		if utf8.FullRune(tail) || !utf8.Valid(data[:len(data)-i]) {
			return false
		}
		s.carry = append([]byte{}, tail...)
		return true
	}
	return false
}

// loadManifest reads and decodes pack.json. A missing or unreadable file is a
// genuine error (the caller cannot judge anything); one that is not a regular
// file, past the caller's bound or malformed is a finding, and fatal=true
// tells Verify to stop: the pack is judgeable as wrong, but nothing else can
// be said about it.
func loadManifest(fsys fs.FS, top []fs.DirEntry, lim Limits) (Manifest, []Finding, bool, error) {
	var entry fs.DirEntry
	for _, d := range top {
		if d.Name() == manifestFile {
			entry = d
		}
	}
	if entry == nil {
		return Manifest{}, nil, false, fmt.Errorf("read %s: %w", manifestFile, fs.ErrNotExist)
	}
	if kind := kindOf(entry); kind != kindRegular {
		return Manifest{}, []Finding{refusal(manifestFile, kind)}, true, nil
	}
	f, openErr := fsys.Open(manifestFile)
	if openErr != nil {
		return Manifest{}, nil, false, fmt.Errorf("read %s: %w", manifestFile, openErr)
	}
	src := &source{r: f, limit: lim.FileBytes}
	man, detail := decodeManifest(src)
	closeErr := f.Close()
	fatal := func(code, text string) (Manifest, []Finding, bool, error) {
		return man, []Finding{{Code: code, File: manifestFile, Detail: text}}, true, nil
	}
	switch {
	case src.ioErr != nil:
		return Manifest{}, nil, false, fmt.Errorf("read %s: %w", manifestFile, src.ioErr)
	case src.tooLarge:
		return fatal("manifest_too_large", fmt.Sprintf("more than the %d bytes this run reads of it", lim.FileBytes))
	case src.notUTF8:
		return fatal("manifest_invalid", "pack.json is not valid UTF-8")
	case detail != "":
		// A decode failure is a finding, not an error: the pack is still
		// judgeable, it is simply malformed.
		return fatal("manifest_invalid", detail)
	case closeErr != nil:
		return Manifest{}, nil, false, fmt.Errorf("read %s: %w", manifestFile, closeErr)
	}
	// An unknown format string makes the blocks unjudgeable: v1 rules say
	// nothing about a ctx-pack/2 layout, so one finding is the whole answer.
	if man.Format != FormatV1 {
		return fatal("format_unsupported", fmt.Sprintf("%q, this verifier understands %q", man.Format, FormatV1))
	}
	return man, nil, false, nil
}

// decodeManifest reads pack.json as a stream, token by token: its keys letter
// for letter and once each, one JSON document, each block entry as it comes.
// Nothing of the file is held beyond the manifest it builds, so the reader
// needs no cap on the file to stay within the memory the entries take. The
// returned detail is "" for a manifest that decoded, and for one of another
// format.
//
// format is the first key, and a value other than FormatV1 ends the read right
// there with nothing but Format set: a later number may have keys and shapes
// this reader does not know, and judging them by the rules of ctx-pack/1 would
// name the wrong fault. The caller compares Format.
func decodeManifest(r io.Reader) (Manifest, string) {
	var man Manifest
	// Where the value of each key goes; blocks is read entry by entry.
	fields := map[string]any{
		"format": &man.Format, "pack_id": &man.PackID, "source": &man.Source,
		"name": &man.Name, "version": &man.Version, "title": &man.Title,
		"description": &man.Description, "license": &man.License, "ceiling": &man.Ceiling,
		"generated_by": &man.GeneratedBy, "ctx_version": &man.CtxVersion, "generated_at": &man.GeneratedAt,
		"links_sha256": &man.LinksSHA256, "manifest_sha256": &man.ManifestSHA256, "signature": &man.Signature,
	}
	dec := json.NewDecoder(r)
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return man, "pack.json is not one JSON object" + errText(err)
	}
	seen := map[string]bool{}
	for dec.More() {
		key, fault := objectKey(dec, seen, manifestKeys)
		if fault != "" {
			return man, fault
		}
		if len(seen) == 1 && key != "format" {
			return man, fmt.Sprintf("the first key is %q, want \"format\"", key)
		}
		if key == "blocks" {
			if man.Blocks, fault = decodeEntries(dec); fault != "" {
				return man, fault
			}
			continue
		}
		if err := dec.Decode(fields[key]); err != nil {
			return man, key + ": " + err.Error()
		}
		if man.Format != FormatV1 {
			return man, ""
		}
	}
	if _, err := dec.Token(); err != nil {
		return man, err.Error()
	}
	// Exactly one JSON document: a second value after the object would let
	// two readers disagree about name and version of the same pack.
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return man, "trailing data after the manifest object"
	}
	return man, ""
}

// decodeEntries reads the blocks array, one entry at a time.
func decodeEntries(dec *json.Decoder) ([]ManifestEntry, string) {
	tok, err := dec.Token()
	if err != nil {
		return nil, "blocks: " + err.Error()
	}
	if tok == nil {
		return nil, "" // null: no blocks, reported as blocks_empty
	}
	if tok != json.Delim('[') {
		return nil, "blocks is not an array"
	}
	var out []ManifestEntry
	for i := 0; dec.More(); i++ {
		if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
			return nil, fmt.Sprintf("blocks[%d] is not an object%s", i, errText(err))
		}
		var e ManifestEntry
		seen := map[string]bool{}
		for dec.More() {
			key, fault := objectKey(dec, seen, entryKeys)
			if fault != "" {
				return nil, fmt.Sprintf("blocks[%d]: %s", i, fault)
			}
			field := &e.File
			if key == "sha256" {
				field = &e.SHA256
			}
			if err := dec.Decode(field); err != nil {
				return nil, fmt.Sprintf("blocks[%d]: %s: %s", i, key, err.Error())
			}
		}
		if _, err := dec.Token(); err != nil {
			return nil, fmt.Sprintf("blocks[%d]: %s", i, err.Error())
		}
		out = append(out, e)
	}
	if _, err := dec.Token(); err != nil {
		return nil, "blocks: " + err.Error()
	}
	return out, ""
}

// objectKey reads the next key of the object the decoder stands in and names
// the fault when it appears twice or is not, letter for letter, one of
// allowed. encoding/json keeps the last of two equal keys and matches a key in
// any letter case; both let two readers disagree about the same bytes.
func objectKey(dec *json.Decoder, seen, allowed map[string]bool) (string, string) {
	tok, err := dec.Token()
	if err != nil {
		return "", err.Error()
	}
	key, ok := tok.(string)
	if !ok {
		return "", "a key is not a string"
	}
	if seen[key] {
		return "", fmt.Sprintf("duplicate key %q — two readers would disagree about its value", key)
	}
	seen[key] = true
	if !allowed[key] {
		return "", fmt.Sprintf("unknown key %q — keys are matched letter for letter, lowercase", key)
	}
	return key, ""
}

// errText is ": <err>" for an error and "" for none.
func errText(err error) string {
	if err == nil {
		return ""
	}
	return ": " + err.Error()
}

// keyFault reads the keys of one JSON object by the rule of objectKey, and
// refuses a key whose value is null: absent and null would be two spellings of
// the same link. "" means no fault; a value that is not an object is left to
// the decoder.
func keyFault(raw []byte, allowed map[string]bool) string {
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return ""
	}
	seen := map[string]bool{}
	for dec.More() {
		key, fault := objectKey(dec, seen, allowed)
		if fault != "" {
			return fault
		}
		var value json.RawMessage
		if decErr := dec.Decode(&value); decErr != nil {
			return ""
		}
		if string(value) == "null" {
			return fmt.Sprintf("key %q is null — a key that says nothing is left out", key)
		}
	}
	return ""
}

// firstManifestForbidden returns the first character a text field of the
// manifest may not hold: what a block header refuses, and U+2028, U+2029 and
// U+FFFD on top.
func firstManifestForbidden(s string) (rune, bool) {
	if r, bad := firstHeaderControl(s); bad {
		return r, true
	}
	for _, r := range s {
		if r == 0x2028 || r == 0x2029 || r == utf8.RuneError {
			return r, true
		}
	}
	return 0, false
}

// validateManifest judges the fields of pack.json.
func validateManifest(man Manifest) []Finding {
	var out []Finding
	add := func(code, detail string) {
		out = append(out, Finding{Code: code, File: manifestFile, Detail: detail})
	}
	if !uuidRe.MatchString(man.PackID) {
		add("pack_id_invalid", fmt.Sprintf("%q: want a lowercase UUID (8-4-4-4-12 hex digits)", man.PackID))
	}
	if !uuidRe.MatchString(man.Source) {
		add("source_invalid", fmt.Sprintf("%q: want a lowercase UUID (8-4-4-4-12 hex digits)", man.Source))
	}
	if !nameRe.MatchString(man.Name) {
		add("name_invalid", fmt.Sprintf("%q: lowercase [a-z0-9-], max %d chars, no leading/trailing hyphen", man.Name, MaxNameLen))
	}
	if man.Version < 1 || man.Version > MaxVersion {
		add("version_invalid", fmt.Sprintf("%d, must be between 1 and %d", man.Version, MaxVersion))
	}
	if strings.TrimSpace(man.Title) == "" {
		add("title_missing", "pack title is empty")
	}
	// The text fields go into the canonical form as they are. A character
	// that JSON encoders write differently would give the same manifest
	// different hashes, and one that only stands in for bytes that were not
	// text (U+FFFD, from a raw byte or a lone surrogate escape) says the
	// field was not read as written.
	for _, f := range []struct{ key, value string }{
		{"title", man.Title}, {"description", man.Description},
		{"license", man.License}, {"generated_by", man.GeneratedBy},
		{"ctx_version", man.CtxVersion},
	} {
		if r, bad := firstManifestForbidden(f.value); bad {
			add("manifest_text_invalid", fmt.Sprintf("%s carries U+%04X — a control character, a line or paragraph separator, a bidi override or the replacement character", f.key, r))
		}
	}
	if strings.TrimSpace(man.License) == "" {
		add("license_missing", "license is empty (SPDX id, or \"proprietary\")")
	}
	if levelRank(man.Ceiling) < 0 {
		add("ceiling_invalid", fmt.Sprintf("%q: want one of %s", man.Ceiling, strings.Join(levels, ", ")))
	}
	if strings.TrimSpace(man.GeneratedBy) == "" {
		add("generator_missing", "generated_by is empty")
	}
	if strings.TrimSpace(man.CtxVersion) == "" {
		add("ctx_version_missing", "ctx_version is missing or empty — a pack names the version of the ctx that wrote it")
	}
	if at, timeErr := time.Parse(time.RFC3339, man.GeneratedAt); timeErr != nil || !isoRe.MatchString(man.GeneratedAt) || at.Year() < 1 {
		add("generated_at_invalid", fmt.Sprintf("%q, want RFC3339 UTC seconds in the years 0001 to 9999 (2026-12-11T16:00:00Z)", man.GeneratedAt))
	}
	if man.LinksSHA256 != "" && !hex64Re.MatchString(man.LinksSHA256) {
		add("links_hash_invalid", fmt.Sprintf("%q is not a lowercase hex SHA-256", man.LinksSHA256))
	}
	if len(man.Blocks) == 0 {
		add("blocks_empty", "a pack holds at least one block")
	}
	want, hashErr := ManifestHash(man)
	if hashErr != nil {
		add("manifest_hash_error", hashErr.Error())
	} else if man.ManifestSHA256 != want {
		add("manifest_hash_mismatch", fmt.Sprintf("manifest_sha256 %q does not match the manifest (%s)", man.ManifestSHA256, want))
	}
	return out
}

// packLayout is what the pack directory holds, read from directory entries
// alone.
type packLayout struct {
	// blockFiles maps every entry of blocks/ ("blocks/<name>") to its kind.
	blockFiles map[string]entryKind
	// blocksReadable is false when blocks/ is missing or not a directory;
	// its files are then not judged (the reason is a finding already).
	blocksReadable bool
	// links is true when links.jsonl is a regular file.
	links bool
}

// readLayout judges the top level of the pack and lists blocks/. An entry
// whose name starts with a dot is skipped unread.
func readLayout(fsys fs.FS, top []fs.DirEntry) (packLayout, []Finding, error) {
	layout := packLayout{blockFiles: map[string]entryKind{}}
	var out []Finding
	hasBlocks := false
	for _, d := range top {
		name := d.Name()
		switch {
		case strings.HasPrefix(name, "."), name == manifestFile:
			// Not part of the pack, or judged by loadManifest.
		case name == blocksDir:
			hasBlocks = true
			if d.IsDir() {
				layout.blocksReadable = true
			} else {
				// A symlink named blocks would lead every block read out of
				// the pack; a file named blocks holds none.
				out = append(out, refusal(blocksDir, kindOf(d)))
			}
		case reserved[name]:
			out = append(out, Finding{Code: "reserved_name", File: name,
				Detail: "reserved for a later format version — ctx-pack/1 refuses it so a later version can introduce it without re-reading old packs"})
		case allowedTopLevel[name]:
			if kind := kindOf(d); kind != kindRegular {
				out = append(out, refusal(name, kind))
			} else if name == linksFile {
				layout.links = true
			}
		default:
			out = append(out, Finding{Code: "unexpected_entry", File: name,
				Detail: "not part of ctx-pack/1 — beside blocks/ a pack holds pack.json, links.jsonl, README.md, LICENSE and entries whose name starts with a dot"})
		}
	}
	if !hasBlocks {
		// Every manifest line then reports its own file_missing.
		layout.blocksReadable = true
		return layout, out, nil
	}
	if !layout.blocksReadable {
		return layout, out, nil
	}
	entries, err := fs.ReadDir(fsys, blocksDir)
	if err != nil {
		return layout, out, fmt.Errorf("read %s: %w", blocksDir, err)
	}
	for _, d := range entries {
		layout.blockFiles[blocksDir+"/"+d.Name()] = kindOf(d)
	}
	return layout, out, nil
}

// validateBlocks judges the files of blocks/ against the manifest and the
// format, and returns the ids of the blocks it could read. Both directions
// matter: a file the manifest does not list, and a manifest line whose file is
// missing, are both findings — otherwise a pack could hide a block from the
// importer's completeness check.
func validateBlocks(fsys fs.FS, man Manifest, layout packLayout, lim Limits) (map[string]bool, []Finding, error) {
	ids := map[string]bool{}
	var out []Finding
	listed := make(map[string]bool, len(man.Blocks))
	for _, e := range man.Blocks {
		if listed[e.File] {
			out = append(out, Finding{Code: "manifest_duplicate_file", File: e.File,
				Detail: "the same file is listed twice"})
			continue
		}
		listed[e.File] = true
		if !fileRe.MatchString(e.File) {
			out = append(out, Finding{Code: "file_path_invalid", File: e.File,
				Detail: "want blocks/<id>.md with the block's lowercase UUID as id"})
		}
		if !hex64Re.MatchString(e.SHA256) {
			out = append(out, Finding{Code: "hash_invalid", File: e.File,
				Detail: fmt.Sprintf("%q is not a lowercase hex SHA-256", e.SHA256)})
		}
	}
	if !layout.blocksReadable {
		return ids, out, nil
	}
	onDisk := make([]string, 0, len(layout.blockFiles))
	for f := range layout.blockFiles {
		onDisk = append(onDisk, f)
	}
	sort.Strings(onDisk)
	for _, f := range onDisk {
		if listed[f] {
			continue // judged with its manifest line below
		}
		if kind := layout.blockFiles[f]; kind != kindRegular {
			out = append(out, refusal(f, kind))
			continue
		}
		out = append(out, Finding{Code: "file_not_in_manifest", File: f,
			Detail: "file present in the pack but missing from pack.json's blocks array"})
	}

	ceiling := levelRank(man.Ceiling)
	seenIdentity := map[[sha256.Size]byte]string{}
	judged := map[string]bool{}
	for _, e := range man.Blocks {
		if judged[e.File] || !fileRe.MatchString(e.File) {
			// A repeated or malformed line is reported above; judging it again
			// would turn one defect into several findings.
			continue
		}
		judged[e.File] = true
		kind, present := layout.blockFiles[e.File]
		if !present {
			out = append(out, Finding{Code: "file_missing", File: e.File,
				Detail: "listed in pack.json's blocks array but not present in the pack"})
			continue
		}
		if kind != kindRegular {
			out = append(out, refusal(e.File, kind))
			continue
		}
		id, findings, blockErr := validateBlock(fsys, e, lim, ceiling, seenIdentity)
		out = append(out, findings...)
		if blockErr != nil {
			return ids, out, blockErr
		}
		if id != "" {
			ids[id] = true
		}
	}
	return ids, out, nil
}

// validateBlock checks the file behind one manifest line: its hash, its
// frontmatter and its fields, its id against the file name, its level against the
// pack's ceiling, and that no earlier block has its (category, title). It
// returns the block's id when the header gave a valid one.
func validateBlock(fsys fs.FS, e ManifestEntry, lim Limits, ceiling int, seenIdentity map[[sha256.Size]byte]string) (string, []Finding, error) {
	var out []Finding
	stem := fileRe.FindStringSubmatch(e.File)[1]
	data, tooLarge, nul, readErr := readBlock(fsys, e.File, lim.FileBytes)
	if readErr != nil {
		if errors.Is(readErr, fs.ErrNotExist) {
			return "", append(out, Finding{Code: "file_missing", File: e.File, Detail: readErr.Error()}), nil
		}
		// A permission or I/O error is the environment, not the pack: the CLI
		// turns this into exit 1, the same way an unreadable pack.json does.
		return "", out, fmt.Errorf("%s: %w", e.File, readErr)
	}
	if tooLarge {
		// The block is in the pack and was not read: its id is the file's,
		// so that a link to it is not reported as leading nowhere.
		return stem, append(out, Finding{Code: "file_too_large", File: e.File,
			Detail: fmt.Sprintf("more than the %d bytes this run reads of it", lim.FileBytes)}), nil
	}
	if nul {
		return "", append(out, Finding{Code: "content_nul", File: e.File,
			Detail: "the file carries a NUL byte and is not read further"}), nil
	}
	sum := sha256.Sum256(data)
	if got := hex.EncodeToString(sum[:]); got != e.SHA256 {
		out = append(out, Finding{Code: "hash_mismatch", File: e.File,
			Detail: fmt.Sprintf("file hashes to %s, manifest says %s", got, e.SHA256)})
	}
	// The whole block file must be valid UTF-8: an import carries block files
	// as JSON strings, where an invalid byte would be rewritten as U+FFFD and
	// the file would no longer match its hash.
	if !utf8.Valid(data) {
		return "", append(out, Finding{Code: "frontmatter_invalid", File: e.File,
			Detail: "block file is not valid UTF-8 — invalid bytes would be rewritten (U+FFFD) on import and no longer match the manifest hash"}), nil
	}
	var fm Frontmatter
	var content []byte
	// Inverted on purpose: a malformed header is a finding about the pack, not
	// an error of the environment, and the linter reads "if err != nil
	// { return nil }" as a swallowed error.
	if parsed, body, parseErr := ParseFrontmatter(data); parseErr == nil {
		fm, content = parsed, body
	} else {
		return "", append(out, Finding{Code: "frontmatter_invalid", File: e.File, Detail: parseErr.Error()}), nil
	}
	for _, f := range validateFrontmatter(fm, content) {
		f.File = e.File
		out = append(out, f)
	}
	id := ""
	switch {
	case headerHasForbidden(fm.ID) || !uuidRe.MatchString(fm.ID):
		// id_invalid or frontmatter_invalid, reported by validateFrontmatter.
	case fm.ID != stem:
		out = append(out, Finding{Code: "id_mismatch", File: e.File,
			Detail: fmt.Sprintf("frontmatter id %q, file name says %q", fm.ID, stem)})
	default:
		// The same id, but not fm.ID: that is a piece of the block's header,
		// and keeping it would keep the whole header, title and metadata.
		id = stem
	}
	if rank := levelRank(fm.Sensitivity); rank >= 0 && ceiling >= 0 && rank > ceiling {
		out = append(out, Finding{Code: "sensitivity_above_ceiling", File: e.File,
			Detail: fmt.Sprintf("the block is %s, the pack's ceiling is %s", fm.Sensitivity, levels[ceiling])})
	}
	// A title has no cap, so what is held per block is a hash of the pair, and
	// the finding shows the beginning of both.
	key := sha256.Sum256([]byte(fm.Category + "\x00" + fm.Title))
	if prev, ok := seenIdentity[key]; ok {
		out = append(out, Finding{Code: "identity_collision", File: e.File,
			Detail: fmt.Sprintf("(category %.100q, title %.100q) already used by %s — the import writes one scope, where the pair names one block", fm.Category, fm.Title, prev)})
	} else {
		seenIdentity[key] = e.File
	}
	return id, out, nil
}

// validateLinks judges links.jsonl against the manifest and the blocks: the
// file and links_sha256 come together or not at all, the hash covers the
// bytes, and every line is one link with at least one end in the pack. It
// returns the number of links read.
func validateLinks(fsys fs.FS, man Manifest, layout packLayout, ids map[string]bool, lim Limits) (int, []Finding, error) {
	finding := func(code, detail string) []Finding {
		return []Finding{{Code: code, File: linksFile, Detail: detail}}
	}
	switch {
	case !layout.links && man.LinksSHA256 == "":
		return 0, nil, nil
	case !layout.links:
		return 0, finding("links_file_missing", "pack.json carries links_sha256, but the pack holds no links.jsonl"), nil
	case man.LinksSHA256 == "":
		return 0, finding("links_hash_missing", "the pack holds links.jsonl, but pack.json carries no links_sha256"), nil
	}
	f, openErr := fsys.Open(linksFile)
	if openErr != nil {
		return 0, nil, fmt.Errorf("%s: %w", linksFile, openErr)
	}
	count, out, sum, src := readLinks(f, lim, ids)
	closeErr := f.Close()
	switch {
	case src.ioErr != nil:
		return 0, nil, fmt.Errorf("%s: %w", linksFile, src.ioErr)
	case src.tooLarge:
		return 0, finding("links_too_large", fmt.Sprintf("more than the %d bytes this run reads of it", lim.FileBytes)), nil
	case src.notUTF8:
		return 0, finding("link_invalid", "links.jsonl is not valid UTF-8"), nil
	case closeErr != nil:
		return 0, nil, fmt.Errorf("%s: %w", linksFile, closeErr)
	}
	// sum is "" when the read ended early: the file is then refused already.
	if sum != "" && sum != man.LinksSHA256 && hex64Re.MatchString(man.LinksSHA256) {
		out = append(out, finding("links_hash_mismatch",
			fmt.Sprintf("file hashes to %s, manifest says %s", sum, man.LinksSHA256))...)
	}
	return count, out, nil
}

// readLinks reads links.jsonl as a stream, line by line, and returns the
// number of links, the findings about lines and the file's hash. What it
// holds grows with the links it keeps (one entry each, to refuse a repeat),
// never with the size of the file.
func readLinks(f io.Reader, lim Limits, ids map[string]bool) (int, []Finding, string, *source) {
	src := &source{r: f, limit: lim.FileBytes}
	hash := sha256.New()
	br := bufio.NewReaderSize(io.TeeReader(src, hash), 64<<10)
	var out []Finding
	seen := map[string]int{}
	count, faults := 0, 0
	fault := func(lineNo int, detail string) {
		faults++
		if faults <= maxLinkFindings {
			out = append(out, Finding{Code: "link_invalid", File: linksFile,
				Detail: fmt.Sprintf("line %d: %s", lineNo, detail)})
		}
	}
	var buf []byte
	for lineNo := 1; ; lineNo++ {
		var detail string
		var terminated, any bool
		var stop bool
		buf, detail, terminated, any, stop = readLinkLine(br, buf)
		if stop {
			// No line of a link file holds such a byte, so nothing after it
			// is worth the read: a sparse file ends here.
			// The line that ends the read is always written, past the cap
			// too, and the count of the unlisted ones with it.
			out = append(out, Finding{Code: "link_invalid", File: linksFile,
				Detail: fmt.Sprintf("line %d: %s — the file is not read further", lineNo, detail)})
			if faults > maxLinkFindings {
				out = append(out, Finding{Code: "link_invalid", File: linksFile,
					Detail: fmt.Sprintf("%d more lines with a fault are not listed", faults-maxLinkFindings)})
			}
			return count, out, "", src
		}
		if !terminated {
			if any {
				fault(lineNo, "the last line does not end with a line feed")
			}
			break
		}
		var link Link
		if detail == "" {
			link, detail = parseLink(buf)
		}
		if detail == "" {
			// A dream link is one per ordered pair, a structural link one
			// per ordered pair and class: the keys of the two tables.
			key := link.Kind + " " + link.Source + ">" + link.Target
			if link.Kind == KindStructural {
				key += " " + link.Relationship
			}
			switch prev, dup := seen[key]; {
			case dup && link.Kind == KindStructural:
				detail = fmt.Sprintf("the same source, target and class as line %d", prev)
			case dup:
				detail = fmt.Sprintf("the same source and target as line %d", prev)
			case !ids[link.Source] && !ids[link.Target]:
				detail = "neither end is a block of this pack"
			default:
				seen[key] = lineNo
				count++
			}
		}
		if detail != "" {
			fault(lineNo, detail)
		}
	}
	if faults > maxLinkFindings {
		out = append(out, Finding{Code: "link_invalid", File: linksFile,
			Detail: fmt.Sprintf("%d more lines with a fault are not listed", faults-maxLinkFindings)})
	}
	return count, out, hex.EncodeToString(hash.Sum(nil)), src
}

// readLinkLine reads one line into buf, without its line feed. A line that
// does not begin with { is skipped without being kept, so a file of line feeds
// or of one endless line that is no JSON costs no memory: detail names that
// fault. stop is true at a NUL or another raw control byte: the caller ends
// the read there. terminated is false at the end of the file (or of the read,
// see source), and any then says whether bytes without a line feed were left.
func readLinkLine(br *bufio.Reader, buf []byte) (line []byte, detail string, terminated, any, stop bool) {
	buf = buf[:0]
	first := true
	for {
		chunk, err := br.ReadSlice('\n')
		if n := len(chunk); n > 0 && chunk[n-1] == '\n' {
			terminated = true
			chunk = chunk[:n-1]
		}
		any = any || len(chunk) > 0
		switch {
		case bytes.IndexByte(chunk, '\r') >= 0:
			return buf, "CR in the line — ctx-pack/1 requires LF", terminated, any, true
		case hasRawControl(chunk):
			return buf, "a raw control character in the line", terminated, any, true
		case detail != "":
		case first && (terminated || len(chunk) > 0) && !bytes.HasPrefix(chunk, []byte("{")):
			detail = "not a JSON object of a link"
		default:
			buf = append(buf, chunk...)
		}
		if len(chunk) > 0 {
			first = false
		}
		if terminated || !errors.Is(err, bufio.ErrBufferFull) {
			return buf, detail, terminated, any, false
		}
	}
}

// hasRawControl reports a byte below U+0020 or DEL. JSON allows none of them
// inside a string, and a link line has no layout that would need one.
func hasRawControl(b []byte) bool {
	for _, c := range b {
		if c < 0x20 || c == 0x7f {
			return true
		}
	}
	return false
}

// parseLink reads one line of links.jsonl: one JSON object from its first
// byte to its last. The returned detail is "" for a well-formed link and says
// what is wrong otherwise.
func parseLink(raw []byte) (Link, string) {
	var link Link
	if !bytes.HasPrefix(raw, []byte("{")) || !bytes.HasSuffix(raw, []byte("}")) {
		return link, "not a JSON object of a link: the line begins with { and ends with }"
	}
	// The line is text a person may read in a diff: like a block header it
	// holds no raw C1 control, DEL or bidi character (the writer escapes
	// them), and like metadata no escape of half a surrogate pair.
	if r, bad := firstHeaderControl(string(raw)); bad {
		return link, fmt.Sprintf("a raw control or bidi character U+%04X in the line — it is written as an escape", r)
	}
	if loneSurrogateEscape(raw) {
		return link, "an escape of half a surrogate pair — it stands for no character"
	}
	if detail := keyFault(raw, linkKeys); detail != "" {
		return link, detail
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&link); err != nil {
		return link, "not a JSON object of a link: " + err.Error()
	}
	if _, tokErr := dec.Token(); !errors.Is(tokErr, io.EOF) {
		return link, "trailing data after the link object"
	}
	switch {
	case link.Kind != KindDream && link.Kind != KindStructural:
		return link, fmt.Sprintf("kind %q: want %s or %s", link.Kind, KindDream, KindStructural)
	case !uuidRe.MatchString(link.Source):
		return link, fmt.Sprintf("source %q is not a lowercase UUID", link.Source)
	case !uuidRe.MatchString(link.Target):
		return link, fmt.Sprintf("target %q is not a lowercase UUID", link.Target)
	case link.Source == link.Target:
		return link, "source and target are the same block"
	}
	if link.CreatedAt != nil {
		if _, ok := stamp(*link.CreatedAt); !ok {
			return link, "created_at " + stampDetail(*link.CreatedAt)
		}
	}
	if link.Metadata != nil {
		if detail := metadataFault(link.Metadata); detail != "" {
			return link, "metadata: " + detail
		}
	}
	if link.Kind == KindStructural {
		return link, structuralFault(link)
	}
	return link, dreamFault(link)
}

// structuralFault judges what only a structural link carries.
func structuralFault(link Link) string {
	switch {
	case !classRe.MatchString(link.Relationship):
		return fmt.Sprintf("relationship %q: a structural link names its class, lowercase [a-z0-9-], at most 50 characters, starting with a letter or digit", link.Relationship)
	case dreamRelationships[link.Relationship]:
		return fmt.Sprintf("relationship %q is a dream relationship and no class of a structural link", link.Relationship)
	case link.Confidence != nil, link.RawConfidence != nil, link.Pinned != nil, link.Rationale != nil, link.DreamVersion != nil:
		return "confidence, raw_confidence, pinned, rationale and dream_version belong to a dream link"
	case link.Origin != nil && !classRe.MatchString(*link.Origin):
		return fmt.Sprintf("origin %q: want a name in lowercase [a-z0-9-], at most 50 characters, starting with a letter or digit", *link.Origin)
	}
	return ""
}

// dreamFault judges what only a dream link carries.
func dreamFault(link Link) string {
	unit := func(v *float64) bool { return v == nil || (*v >= 0 && *v <= 1) }
	switch {
	case link.Origin != nil:
		return "origin belongs to a structural link"
	case !unit(link.Confidence):
		return fmt.Sprintf("confidence %v is outside 0 to 1", *link.Confidence)
	case !unit(link.RawConfidence):
		return fmt.Sprintf("raw_confidence %v is outside 0 to 1", *link.RawConfidence)
	case link.DreamVersion != nil && (*link.DreamVersion < 0 || *link.DreamVersion > maxDreamVersion):
		return fmt.Sprintf("dream_version %d is outside 0 to %d", *link.DreamVersion, maxDreamVersion)
	case !dreamRelationships[link.Relationship]:
		return fmt.Sprintf("relationship %q: a dream link is topical, factual, causal, recurrent or supersedes", link.Relationship)
	case link.Rationale != nil && strings.ContainsRune(*link.Rationale, 0):
		return "rationale carries NUL"
	}
	return ""
}

// loneSurrogateEscape reports a \uD800–\uDFFF escape in JSON text that is not
// one half of a pair: a high one without a low one right behind it, or a low
// one alone. A decoder reads it as U+FFFD, the character a text may also hold
// for real, so it is told apart here, in the raw text. A literal U+FFFD
// travels; this escape does not.
func loneSurrogateEscape(raw []byte) bool {
	unit := func(i int) (rune, bool) {
		if i+6 > len(raw) || raw[i] != '\\' || raw[i+1] != 'u' {
			return 0, false
		}
		v, err := strconv.ParseUint(string(raw[i+2:i+6]), 16, 16)
		return rune(v), err == nil
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] != '\\' {
			continue
		}
		r, isUnit := unit(i)
		if !isUnit {
			i++ // \\, \" and the other two-character escapes
			continue
		}
		switch {
		case r >= 0xd800 && r <= 0xdbff:
			if low, ok := unit(i + 6); !ok || low < 0xdc00 || low > 0xdfff {
				return true
			}
			i += 11
		case r >= 0xdc00 && r <= 0xdfff:
			return true
		default:
			i += 5
		}
	}
	return false
}

// numericFits reports whether a JSON number is one PostgreSQL's numeric takes,
// the type jsonb keeps a number in: at most 131072 digits before the decimal
// point, counted from the first digit that is not 0, and at most 16383 after
// it, counted as written (1.0e-16383 has 16384). Zero has no digit before the
// point, whatever its exponent says. The rule is checked against PostgreSQL 18
// by the vectors of TestNumericFits.
func numericFits(num string) bool {
	mantissa, exponent, _ := strings.Cut(strings.ToLower(strings.TrimPrefix(num, "-")), "e")
	whole, fraction, _ := strings.Cut(mantissa, ".")
	exp := 0
	if exponent != "" {
		digits := strings.TrimLeft(strings.TrimLeft(exponent, "+-"), "0")
		if len(digits) > 7 {
			// Past any limit; a zero with such an exponent upward is the
			// one number that would still fit, and nobody writes it.
			return false
		}
		exp, _ = strconv.Atoi(digits)
		if strings.HasPrefix(exponent, "-") {
			exp = -exp
		}
	}
	if len(fraction)-exp > 16383 {
		return false
	}
	digits := whole + fraction
	significant := strings.TrimLeft(digits, "0")
	if significant == "" {
		return true
	}
	return len(whole)+exp-(len(digits)-len(significant)) <= 131072
}

// metadataFault judges a metadata value, of a block or of a dream link: one
// JSON object, no key twice in any object of it, and no string or key that
// PostgreSQL's jsonb refuses or that only stands in for bytes that were not
// text (NUL, U+FFFD from a lone surrogate escape), no number jsonb cannot
// hold, and no top-level key that stays on its instance. "" means none.
func metadataFault(raw []byte) string {
	type frame struct {
		object bool
		key    bool // an object: the next string is a key
		seen   map[string]bool
	}
	if loneSurrogateEscape(raw) {
		return "an escape of half a surrogate pair — it stands for no character and jsonb refuses it"
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return "want one JSON object"
	}
	stack := []frame{{object: true, key: true, seen: map[string]bool{}}}
	for len(stack) > 0 {
		top := &stack[len(stack)-1]
		tok, err := dec.Token()
		if err != nil {
			return "not valid JSON: " + err.Error()
		}
		if text, isString := tok.(string); isString {
			if strings.ContainsRune(text, 0) {
				return "a key or a string carries NUL"
			}
			if top.object && top.key {
				if top.seen[text] {
					return fmt.Sprintf("duplicate key %q — two readers would disagree about its value", text)
				}
				top.seen[text] = true
				if len(stack) == 1 && LocalMetadataKey(text) {
					return fmt.Sprintf("key %q belongs to the instance that wrote it and does not travel", text)
				}
				top.key = false
				continue
			}
		}
		if num, isNumber := tok.(json.Number); isNumber && !numericFits(string(num)) {
			return fmt.Sprintf("number %.40s… is outside what PostgreSQL's numeric holds", string(num))
		}
		if delim, isDelim := tok.(json.Delim); isDelim && (delim == '}' || delim == ']') {
			stack = stack[:len(stack)-1]
			continue
		}
		// A value begins here; in an object the next string is a key again.
		top.key = top.object
		switch tok {
		case json.Delim('{'):
			stack = append(stack, frame{object: true, key: true, seen: map[string]bool{}})
		case json.Delim('['):
			stack = append(stack, frame{})
		}
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return "trailing data after the object"
	}
	return ""
}

func finish(r Report) Report {
	sort.SliceStable(r.Findings, func(i, j int) bool {
		if r.Findings[i].File != r.Findings[j].File {
			return r.Findings[i].File < r.Findings[j].File
		}
		return r.Findings[i].Code < r.Findings[j].Code
	})
	return r
}
