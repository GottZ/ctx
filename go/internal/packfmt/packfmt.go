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
// grammar only — "key: value" lines and "key: [a, b]" lists — and refuses
// anything else: nesting, anchors, aliases, tags (!!str), multi-line scalars,
// duplicate keys, unknown keys, keys with spaces, control characters. That is
// the whole point of a strict format, and it removes an entire attack class
// (alias bombs, billion-laughs, implicit typing surprises) instead of
// configuring a parser to be safe.
package packfmt

import (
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
	"strings"
	"time"
	"unicode/utf8"
)

// FormatV1 is the only format string this package understands.
const FormatV1 = "ctx-pack/1"

const (
	// MaxBlockBytes is the content cap of one block, mirroring the store's own
	// content limit (50 KB, docs/api.md). A pack that verifies here must not
	// fail later with 413 on the write path.
	MaxBlockBytes = 50 * 1024
	// MaxBlockFileBytes bounds one block file, header included. The verifier
	// reads no more than this of any block file, whatever its size on disk.
	MaxBlockFileBytes = 1 << 20
	// MaxManifestBytes bounds pack.json itself.
	MaxManifestBytes = 10 << 20
	// MaxLinksBytes bounds links.jsonl.
	MaxLinksBytes = 10 << 20
	// MaxBlocks is the most blocks one pack may hold; a larger set is split
	// into two packs.
	MaxBlocks = 1000
	// MaxNameLen is the pack-name limit. An import writes by default into the
	// scope "<tenant-slug>:pack-<name>" and scopes follow a 24-character rule,
	// so a longer name could never be registered as that scope.
	MaxNameLen = 19
	// MaxVersion is the highest version a pack may carry: the version is
	// stored as a 32-bit integer on the importing side.
	MaxVersion = 1<<31 - 1
	// MaxCategoryBytes, MaxTitleBytes and MaxTagBytes mirror the store caps
	// (category 100 B, title 500 B, EACH tag 2000 B). The tag cap is per tag,
	// not over their sum — that is what the store checks.
	MaxCategoryBytes = 100
	MaxTitleBytes    = 500
	MaxTagBytes      = 2000
	// maxLinkFindings bounds the findings one links.jsonl can produce.
	maxLinkFindings = 50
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
	keyRe   = regexp.MustCompile(`^[a-z]+$`)
	// typeRe is the store's rule for a type name (blocktype.nameFormat).
	typeRe         = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,49}$`)
	relationshipRe = regexp.MustCompile(`^[a-z][a-z_]{0,31}$`)
)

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
		"generated_by": true, "generated_at": true, "links_sha256": true,
		"manifest_sha256": true, "signature": true, "blocks": true,
	}
	entryKeys = map[string]bool{"file": true, "sha256": true}
	linkKeys  = map[string]bool{"source": true, "target": true, "relationship": true, "confidence": true}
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
type Link struct {
	Source       string   `json:"source"`
	Target       string   `json:"target"`
	Relationship string   `json:"relationship"`
	Confidence   *float64 `json:"confidence,omitempty"`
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
		GeneratedAt: man.GeneratedAt, LinksSHA256: man.LinksSHA256, Blocks: blocks,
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
// The verifier opens regular files only and reads a bounded number of bytes of
// each: a symlink, a FIFO or a device is judged by its directory entry and
// never opened.
func Verify(fsys fs.FS) (rep Report, err error) {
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
	man, findings, fatal, loadErr := loadManifest(fsys, top)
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
	ids, blockFindings, blockErr := validateBlocks(fsys, man, layout)
	rep.Findings = append(rep.Findings, blockFindings...)
	if blockErr != nil {
		return rep, blockErr
	}
	links, linkFindings, linkErr := validateLinks(fsys, man, layout, ids)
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

// readBounded reads a regular file up to limit bytes. tooLarge is true when
// the file holds more; the bytes are then not returned.
func readBounded(fsys fs.FS, name string, limit int64) (data []byte, tooLarge bool, err error) {
	f, err := fsys.Open(name)
	if err != nil {
		return nil, false, err
	}
	data, err = io.ReadAll(io.LimitReader(f, limit+1))
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return nil, false, err
	}
	if int64(len(data)) > limit {
		return nil, true, nil
	}
	return data, false, nil
}

// loadManifest reads and decodes pack.json. A missing or unreadable file is a
// genuine error (the caller cannot judge anything); one that is not a regular
// file, too large or malformed is a finding, and fatal=true tells Verify to
// stop: the pack is judgeable as wrong, but nothing else can be said about it.
func loadManifest(fsys fs.FS, top []fs.DirEntry) (Manifest, []Finding, bool, error) {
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
	raw, tooLarge, readErr := readBounded(fsys, manifestFile, MaxManifestBytes)
	if readErr != nil {
		return Manifest{}, nil, false, fmt.Errorf("read %s: %w", manifestFile, readErr)
	}
	if tooLarge {
		return Manifest{}, []Finding{{Code: "manifest_too_large", File: manifestFile,
			Detail: fmt.Sprintf("more than %d bytes", MaxManifestBytes)}}, true, nil
	}
	return decodeManifest(raw)
}

// decodeManifest decodes and judges the pack.json payload itself: its keys,
// one JSON document, the format string. See loadManifest for the
// error/finding/fatal split.
func decodeManifest(raw []byte) (Manifest, []Finding, bool, error) {
	var man Manifest
	invalid := func(detail string) (Manifest, []Finding, bool, error) {
		return man, []Finding{{Code: "manifest_invalid", File: manifestFile, Detail: detail}}, true, nil
	}
	if !utf8.Valid(raw) {
		// encoding/json would read the byte as U+FFFD and say nothing.
		return invalid("pack.json is not valid UTF-8")
	}
	if detail := keyFault(raw, manifestKeys); detail != "" {
		return invalid(detail)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if decodeErr := dec.Decode(&man); decodeErr != nil {
		// A decode failure is a finding, not an error: the pack is still
		// judgeable, it is simply malformed.
		return invalid(decodeErr.Error())
	}
	// An unknown format string makes the blocks unjudgeable: v1 rules say
	// nothing about a ctx-pack/2 layout, so one finding is the whole answer.
	if man.Format != FormatV1 {
		return man, []Finding{{Code: "format_unsupported", File: manifestFile,
			Detail: fmt.Sprintf("%q, this verifier understands %q", man.Format, FormatV1)}}, true, nil
	}
	// Exactly one JSON document: a second value after the object would let
	// two readers disagree about name and version of the same pack.
	if _, tokErr := dec.Token(); tokErr != io.EOF {
		return invalid("trailing data after the manifest object")
	}
	// The entries of the blocks array, by the same key rule as the root.
	var root struct {
		Blocks []json.RawMessage `json:"blocks"`
	}
	if err := json.Unmarshal(raw, &root); err != nil {
		return invalid(err.Error())
	}
	for i, e := range root.Blocks {
		if detail := keyFault(e, entryKeys); detail != "" {
			return invalid(fmt.Sprintf("blocks[%d]: %s", i, detail))
		}
	}
	return man, nil, false, nil
}

// keyFault reads the keys of one JSON object and names the first that appears
// twice or is not, letter for letter, one of allowed. encoding/json keeps the
// last of two equal keys and matches a key in any letter case; both let two
// readers disagree about the same bytes. "" means no fault; a value that is
// not an object is left to the decoder.
func keyFault(raw []byte, allowed map[string]bool) string {
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return ""
	}
	seen := map[string]bool{}
	for dec.More() {
		keyTok, keyErr := dec.Token()
		if keyErr != nil {
			return ""
		}
		key, ok := keyTok.(string)
		if !ok {
			return ""
		}
		if seen[key] {
			return fmt.Sprintf("duplicate key %q — two readers would disagree about its value", key)
		}
		seen[key] = true
		if !allowed[key] {
			return fmt.Sprintf("unknown key %q — keys are matched letter for letter, lowercase", key)
		}
		var skip json.RawMessage
		if decErr := dec.Decode(&skip); decErr != nil {
			return ""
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

// validateManifest judges pack.json against the format and the caps.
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
	if _, timeErr := time.Parse(time.RFC3339, man.GeneratedAt); timeErr != nil || !isoRe.MatchString(man.GeneratedAt) {
		add("generated_at_invalid", fmt.Sprintf("%q, want RFC3339 UTC seconds (2026-12-11T16:00:00Z)", man.GeneratedAt))
	}
	if man.LinksSHA256 != "" && !hex64Re.MatchString(man.LinksSHA256) {
		add("links_hash_invalid", fmt.Sprintf("%q is not a lowercase hex SHA-256", man.LinksSHA256))
	}
	if len(man.Blocks) == 0 {
		add("blocks_empty", "a pack holds at least one block")
	}
	if len(man.Blocks) > MaxBlocks {
		add("blocks_too_many", fmt.Sprintf("%d blocks, limit %d (split into two packs)", len(man.Blocks), MaxBlocks))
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
func validateBlocks(fsys fs.FS, man Manifest, layout packLayout) (map[string]bool, []Finding, error) {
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
	seenIdentity := map[string]string{}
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
		id, findings, blockErr := validateBlock(fsys, e, ceiling, seenIdentity)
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
// frontmatter, the caps, its id against the file name, its level against the
// pack's ceiling, and that no earlier block has its (category, title). It
// returns the block's id when the header gave a valid one.
func validateBlock(fsys fs.FS, e ManifestEntry, ceiling int, seenIdentity map[string]string) (string, []Finding, error) {
	var out []Finding
	stem := fileRe.FindStringSubmatch(e.File)[1]
	data, tooLarge, readErr := readBounded(fsys, e.File, MaxBlockFileBytes)
	if readErr != nil {
		if errors.Is(readErr, fs.ErrNotExist) {
			return "", append(out, Finding{Code: "file_missing", File: e.File, Detail: readErr.Error()}), nil
		}
		// A permission or I/O error is the environment, not the pack: the CLI
		// turns this into exit 1, the same way an unreadable pack.json does.
		return "", out, fmt.Errorf("%s: %w", e.File, readErr)
	}
	if tooLarge {
		return "", append(out, Finding{Code: "file_too_large", File: e.File,
			Detail: fmt.Sprintf("more than %d bytes", MaxBlockFileBytes)}), nil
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
		id = fm.ID
	}
	if rank := levelRank(fm.Sensitivity); rank >= 0 && ceiling >= 0 && rank > ceiling {
		out = append(out, Finding{Code: "sensitivity_above_ceiling", File: e.File,
			Detail: fmt.Sprintf("the block is %s, the pack's ceiling is %s", fm.Sensitivity, levels[ceiling])})
	}
	key := fm.Category + "\x00" + fm.Title
	if prev, ok := seenIdentity[key]; ok {
		out = append(out, Finding{Code: "identity_collision", File: e.File,
			Detail: fmt.Sprintf("(category %q, title %q) already used by %s — the import writes one scope, where the pair names one block", fm.Category, fm.Title, prev)})
	} else {
		seenIdentity[key] = e.File
	}
	return id, out, nil
}

// validateLinks judges links.jsonl against the manifest and the blocks: the
// file and links_sha256 come together or not at all, the hash covers the
// bytes, and every line is one link with at least one end in the pack. It
// returns the number of links read.
func validateLinks(fsys fs.FS, man Manifest, layout packLayout, ids map[string]bool) (int, []Finding, error) {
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
	data, tooLarge, readErr := readBounded(fsys, linksFile, MaxLinksBytes)
	if readErr != nil {
		return 0, nil, fmt.Errorf("%s: %w", linksFile, readErr)
	}
	if tooLarge {
		return 0, finding("links_too_large", fmt.Sprintf("more than %d bytes", MaxLinksBytes)), nil
	}
	var out []Finding
	sum := sha256.Sum256(data)
	if got := hex.EncodeToString(sum[:]); got != man.LinksSHA256 && hex64Re.MatchString(man.LinksSHA256) {
		out = append(out, finding("links_hash_mismatch",
			fmt.Sprintf("file hashes to %s, manifest says %s", got, man.LinksSHA256))...)
	}
	if !utf8.Valid(data) {
		return 0, append(out, finding("link_invalid", "links.jsonl is not valid UTF-8")...), nil
	}
	if len(data) == 0 {
		return 0, out, nil
	}
	if data[len(data)-1] != '\n' {
		return 0, append(out, finding("link_invalid", "the last line does not end with a line feed")...), nil
	}
	// Line by line without a slice of all lines, and seen grows with the
	// links that are kept: a file of line feeds alone is ten million lines.
	seen := map[string]int{}
	count, faults := 0, 0
	rest := string(data)
	for i := 0; rest != ""; i++ {
		var line string
		line, rest, _ = strings.Cut(rest, "\n")
		link, detail := parseLink(line)
		if detail == "" {
			pair := link.Source + ">" + link.Target
			switch prev, dup := seen[pair]; {
			case dup:
				detail = fmt.Sprintf("the same source and target as line %d", prev)
			case !ids[link.Source] && !ids[link.Target]:
				detail = "neither end is a block of this pack"
			default:
				seen[pair] = i + 1
				count++
			}
		}
		if detail == "" {
			continue
		}
		faults++
		if faults > maxLinkFindings {
			continue
		}
		out = append(out, finding("link_invalid", fmt.Sprintf("line %d: %s", i+1, detail))...)
	}
	if faults > maxLinkFindings {
		out = append(out, finding("link_invalid",
			fmt.Sprintf("%d more lines with a fault are not listed", faults-maxLinkFindings))...)
	}
	return count, out, nil
}

// parseLink reads one line of links.jsonl. The returned detail is "" for a
// well-formed link and says what is wrong otherwise.
func parseLink(line string) (Link, string) {
	// The two refusals that need no decoder come before anything is
	// allocated: an empty line costs nothing to refuse.
	if strings.ContainsRune(line, '\r') {
		return Link{}, "CR in the line — ctx-pack/1 requires LF"
	}
	if !strings.HasPrefix(line, "{") {
		return Link{}, "not a JSON object of a link"
	}
	var link Link
	raw := []byte(line)
	if detail := keyFault(raw, linkKeys); detail != "" {
		return link, detail
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&link); err != nil {
		return link, "not a JSON object of a link: " + err.Error()
	}
	if _, tokErr := dec.Token(); tokErr != io.EOF {
		return link, "trailing data after the link object"
	}
	switch {
	case !uuidRe.MatchString(link.Source):
		return link, fmt.Sprintf("source %q is not a lowercase UUID", link.Source)
	case !uuidRe.MatchString(link.Target):
		return link, fmt.Sprintf("target %q is not a lowercase UUID", link.Target)
	case link.Source == link.Target:
		return link, "source and target are the same block"
	case !relationshipRe.MatchString(link.Relationship):
		return link, fmt.Sprintf("relationship %q: want lowercase letters and underscores, at most 32", link.Relationship)
	case link.Confidence != nil && (*link.Confidence < 0 || *link.Confidence > 1):
		return link, fmt.Sprintf("confidence %v is outside 0 to 1", *link.Confidence)
	}
	return link, ""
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
