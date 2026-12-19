// Package packfmt — the ctx-pack/1 format and its verifier.
//
// A pack is a directory, not an archive: pack.json plus blocks/NNNN-<id>.md,
// each block a Markdown file with a strict flat frontmatter. The format is the
// contract between export (which writes it) and import (which reads it); this
// package is the ONE implementation both callers use (CLI on a directory, the
// server on decoded bytes), so the two can never drift apart.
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
	"strconv"
	"strings"
	"unicode/utf8"
)

// FormatV1 is the only format string this package understands.
const FormatV1 = "ctx-pack/1"

const (
	// MaxBlockBytes is the content cap of one block, mirroring the store's own
	// content limit (50 KB, docs/api.md). A pack that verifies here must not
	// fail later with 413 on the write path.
	MaxBlockBytes = 50 * 1024
	// MaxManifestBytes bounds pack.json itself.
	MaxManifestBytes = 10 << 20
	// MaxImportBodyBytes is the request body cap of the pack import routes
	// POST /api/pack/import/{begin,window,finish}. cmd/ctxd mounts this number
	// as the route's body limit and the CLI cuts byte-bounded windows below
	// it, so both ends read the same constant instead of two equal literals.
	MaxImportBodyBytes = 10 << 20
	// MaxBlocks is the most blocks one pack may hold. It follows the plan's
	// target scale (1 000 blocks per pack); a larger set is split
	// into two packs rather than imported in one window.
	MaxBlocks = 1000
	// MaxNameLen is the pack-name limit. The target scope is
	// "<tenant-slug>:pack-<name>" and scopes follow a 24-character rule, so a
	// longer name could never be registered as a scope.
	MaxNameLen = 19
	// MaxIDLen bounds a pack-local block id.
	MaxIDLen = 64
	// MaxCategoryBytes, MaxTitleBytes, MaxTagBytes and MaxTypeBytes mirror the
	// store caps (category 100 B, title 500 B, EACH tag 2000 B). The tag cap is
	// per tag, not over their sum — that is what the store checks.
	MaxCategoryBytes = 100
	MaxTitleBytes    = 500
	MaxTagBytes      = 2000
	MaxTypeBytes     = 100
)

// nameRe is the pack name grammar (lowercase, no leading/trailing hyphen).
var (
	nameRe = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,17}[a-z0-9])?$`)
	idRe   = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)
	// fileRe captures the position and the id: blocks/NNNN-<id>.md.
	fileRe  = regexp.MustCompile(`^blocks/([0-9]{4})-([a-z0-9][a-z0-9-]{0,63})\.md$`)
	hex64Re = regexp.MustCompile(`^[0-9a-f]{64}$`)
	isoRe   = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z$`)
	keyRe   = regexp.MustCompile(`^[a-z]+$`)
)

// reserved names are refused in v1 so a later version can introduce them
// without re-interpreting existing packs.
var reserved = map[string]bool{
	"links.jsonl": true,
	"blobs":       true,
	"pack.sig":    true,
}

// allowedTopLevel are the non-block files a pack may carry: pack.json itself
// and a human-readable README (layout).
var allowedTopLevel = map[string]bool{
	"pack.json": true,
	"README.md": true,
}

// ManifestEntry is one block of pack.json's blocks array.
type ManifestEntry struct {
	File   string `json:"file"`
	SHA256 string `json:"sha256"`
}

// Manifest is pack.json. Block metadata deliberately does NOT live here — it
// lives in each block's frontmatter, so one fact has exactly one home.
type Manifest struct {
	Format         string          `json:"format"`
	Name           string          `json:"name"`
	Version        int             `json:"version"`
	Title          string          `json:"title"`
	Description    string          `json:"description,omitempty"`
	License        string          `json:"license"`
	GeneratedBy    string          `json:"generated_by"`
	GeneratedAt    string          `json:"generated_at"`
	ManifestSHA256 string          `json:"manifest_sha256"`
	Blocks         []ManifestEntry `json:"blocks"`
}

// Frontmatter is the strict block header.
type Frontmatter struct {
	ID       string
	Category string
	Title    string
	Tags     []string
	Type     string // the author's type; NOT binding on the receiving instance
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
	Format   string    `json:"format"`
	Name     string    `json:"name"`
	Version  int       `json:"version"`
	Blocks   int       `json:"blocks"`
	Findings []Finding `json:"findings"`
}

// OK reports whether the pack is consistent.
func (r Report) OK() bool { return len(r.Findings) == 0 }

// ManifestHash is the SHA-256 over the canonical JSON form of the blocks array.
// It is what pack.json's manifest_sha256 carries and what an importer writes
// into its mark, so a later update can prove it compares the same block list.
func ManifestHash(blocks []ManifestEntry) (string, error) {
	// json.Marshal of a slice of structs with fixed field order is canonical
	// for this shape: no maps, no floats, no time values.
	b, err := json.Marshal(blocks)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

// Verify checks a pack directory. fsys is usually os.DirFS(dir); the server
// passes an in-memory FS of the decoded files, which is why this takes an fs.FS
// and not a path. Findings are sorted for deterministic output.
//
// Split into three passes so each stays readable: the manifest itself, its
// claims against the block list, and the blocks against the manifest.
//
// A recovered panic becomes a finding, never a process death: input bytes are
// untrusted, and an exit code 2 that means "findings" must not also mean
// "crashed".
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

	man, findings, fatal, loadErr := loadManifest(fsys)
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
	rep.Name = man.Name
	rep.Version = man.Version
	rep.Blocks = len(man.Blocks)
	rep.Findings = append(rep.Findings, validateManifest(man)...)

	onDisk, symlinks, notRegular, walkErr := listPackFiles(fsys)
	if walkErr != nil {
		return rep, walkErr
	}
	blockFindings, blockErr := validateBlocks(fsys, man, onDisk, symlinks, notRegular)
	rep.Findings = append(rep.Findings, blockFindings...)
	if blockErr != nil {
		return rep, blockErr
	}
	return finish(rep), nil
}

// loadManifest reads and decodes pack.json. A missing or unreadable file is a
// genuine error (the caller cannot judge anything); a malformed one is a
// finding, and fatal=true tells Verify to stop: the pack is judgeable as wrong,
// but nothing else can be said about it.
func loadManifest(fsys fs.FS) (Manifest, []Finding, bool, error) {
	raw, readErr := fs.ReadFile(fsys, "pack.json")
	if readErr != nil {
		return Manifest{}, nil, false, fmt.Errorf("read pack.json: %w", readErr)
	}
	return decodeManifest(raw)
}

// VerifyManifest judges a pack.json the caller holds as BYTES — the server's
// import begin, which receives the manifest before any block file arrives. It
// decodes the payload and applies every rule that needs no file: the manifest
// itself (format, name, version, caps, manifest_sha256) and the shape of each
// blocks entry (path, hash form, duplicate file, NNNN = position). The blocks
// themselves are judged by VerifyWindow as their windows arrive; the returned
// Manifest is the list those windows are checked against.
//
// Same contract as Verify: a payload that cannot be judged at all is an error,
// a malformed one is a finding list (rep.OK() false), and a recovered panic is
// a finding — input bytes are untrusted here too.
func VerifyManifest(raw []byte) (man Manifest, rep Report, err error) {
	rep = Report{Format: FormatV1}
	defer func() {
		if r := recover(); r != nil {
			rep.Findings = append(rep.Findings, Finding{Code: "internal_error",
				Detail: fmt.Sprintf("the verifier recovered from a panic: %v", r)})
			rep = finish(rep)
			err = nil
		}
	}()
	var findings []Finding
	var fatal bool
	man, findings, fatal, err = decodeManifest(raw)
	rep.Findings = append(rep.Findings, findings...)
	if err != nil || fatal {
		return man, finish(rep), err
	}
	rep.Name, rep.Version, rep.Blocks = man.Name, man.Version, len(man.Blocks)
	rep.Findings = append(rep.Findings, validateManifest(man)...)
	rep.Findings = append(rep.Findings, entryShapeFindings(man.Blocks)...)
	return man, finish(rep), nil
}

// VerifyWindow judges the files of ONE import window against the manifest
// entries it carries: the per-block rules Verify applies to a whole pack
// (path shape, hash form, hash over the bytes, the strict frontmatter, the
// store's size caps, the file name's id against the frontmatter id), plus id
// and (category, title) uniqueness INSIDE the window.
//
// What a window cannot see is what a whole-pack Verify sees: a file the
// manifest does not list (the caller matches the window's files against the
// manifest before it builds the FS), and a (category, title) pair that two
// different windows carry. The latter is the CLI verifier's rule; here it
// would need every block's frontmatter at once, which is exactly what the
// window protocol exists to avoid. An importer that skips the offline verify
// therefore cannot corrupt anything: the second block lands on the same row as
// an `updated`, and the finish's block count then falls short of the manifest.
func VerifyWindow(fsys fs.FS, entries []ManifestEntry) (rep Report, err error) {
	rep = Report{Format: FormatV1, Blocks: len(entries)}
	defer func() {
		if r := recover(); r != nil {
			rep.Findings = append(rep.Findings, Finding{Code: "internal_error",
				Detail: fmt.Sprintf("the verifier recovered from a panic: %v", r)})
			rep = finish(rep)
			err = nil
		}
	}()
	rep.Findings = append(rep.Findings, windowEntryShapeFindings(entries)...)
	// An in-memory FS cannot express a symlink or a non-regular file, so both
	// sets stay empty; validateBlock still judges the path and the hash form
	// through windowEntryShapeFindings above.
	seenID := map[string]string{}
	seenIdentity := map[string]string{}
	seenFile := map[string]bool{}
	for _, e := range entries {
		if seenFile[e.File] {
			continue
		}
		seenFile[e.File] = true
		if fileRe.FindStringSubmatch(e.File) == nil {
			continue // file_path_invalid, already reported
		}
		findings, blockErr := validateBlock(fsys, e, nil, nil, seenID, seenIdentity)
		rep.Findings = append(rep.Findings, findings...)
		if blockErr != nil {
			return finish(rep), blockErr
		}
	}
	return finish(rep), nil
}

// entryShapeFindings are the findings about a manifest line that need no file
// behind it: a duplicate listing, a path outside blocks/NNNN-<id>.md, a hash
// that is not a lowercase hex SHA-256, and a NNNN that is not the entry's
// position. ONE implementation for the whole-pack pass (validateBlocks), the
// manifest-only pass (VerifyManifest) and the window pass (VerifyWindow), so
// the three cannot disagree about a manifest line.
func entryShapeFindings(entries []ManifestEntry) []Finding {
	return entryShapeFindingsAt(entries, true)
}

// windowEntryShapeFindings is entryShapeFindings for the files of one import
// window. Path shape, duplicate listing and hash form are judged, but NNNN =
// position is NOT: that is a manifest-level invariant (VerifyManifest at
// begin), and a window is a subset with no absolute offset — the second window
// of a 100-block pack starts at blocks/0101, whose NNNN is its manifest
// position, not 1. Re-judging it window-relative refused every window after
// the first.
func windowEntryShapeFindings(entries []ManifestEntry) []Finding {
	return entryShapeFindingsAt(entries, false)
}

func entryShapeFindingsAt(entries []ManifestEntry, checkOrder bool) []Finding {
	var out []Finding
	seenFile := make(map[string]bool, len(entries))
	for i, e := range entries {
		if seenFile[e.File] {
			out = append(out, Finding{Code: "manifest_duplicate_file", File: e.File,
				Detail: "the same file is listed twice"})
			continue
		}
		seenFile[e.File] = true
		match := fileRe.FindStringSubmatch(e.File)
		if match == nil {
			out = append(out, Finding{Code: "file_path_invalid", File: e.File,
				Detail: "want blocks/NNNN-<id>.md with a lowercase [a-z0-9-] id"})
		} else if checkOrder {
			if n, convErr := strconv.Atoi(match[1]); convErr == nil && n != i+1 {
				// Rule 1: NNNN is the position in the manifest — 1-based,
				// unique, gapless.
				out = append(out, Finding{Code: "block_order_invalid", File: e.File,
					Detail: fmt.Sprintf("NNNN is %04d, but the entry sits at position %d of the blocks array", n, i+1)})
			}
		}
		if !hex64Re.MatchString(e.SHA256) {
			out = append(out, Finding{Code: "hash_invalid", File: e.File,
				Detail: fmt.Sprintf("%q is not a lowercase hex SHA-256", e.SHA256)})
		}
	}
	return out
}

// decodeManifest decodes and judges the pack.json payload itself (size,
// duplicate top-level keys, one JSON document, the format string). See
// loadManifest for the error/finding/fatal split.
func decodeManifest(raw []byte) (Manifest, []Finding, bool, error) {
	var man Manifest
	if len(raw) > MaxManifestBytes {
		return man, []Finding{{Code: "manifest_too_large", File: "pack.json",
			Detail: fmt.Sprintf("%d bytes, limit %d", len(raw), MaxManifestBytes)}}, true, nil
	}
	if dupKey, dup := duplicateTopLevelKey(raw); dup {
		return man, []Finding{{Code: "manifest_invalid", File: "pack.json",
			Detail: fmt.Sprintf("duplicate key %q — two readers would disagree about its value", dupKey)}}, true, nil
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	// Inverted on purpose: a decode failure is a FINDING, not an error — the
	// pack is still judgeable, it is simply malformed. (The linter's nilerr
	// heuristic reads "if err != nil { return nil }" as a swallowed error.)
	if decodeErr := dec.Decode(&man); decodeErr == nil {
		// An unknown format string makes the blocks unjudgeable: v1 rules say
		// nothing about a ctx-pack/2 layout, so one finding is the whole answer.
		if man.Format != FormatV1 {
			return man, []Finding{{Code: "format_unsupported", File: "pack.json",
				Detail: fmt.Sprintf("%q, this verifier understands %q", man.Format, FormatV1)}}, true, nil
		}
		// Exactly one JSON document: a second value after the object would let
		// two readers disagree about name and version of the same pack.
		if _, tokErr := dec.Token(); tokErr != io.EOF {
			return man, []Finding{{Code: "manifest_invalid", File: "pack.json",
				Detail: "trailing data after the manifest object"}}, true, nil
		}
		return man, nil, false, nil
	} else {
		return man, []Finding{{Code: "manifest_invalid", File: "pack.json", Detail: decodeErr.Error()}}, true, nil
	}
}

// validateManifest judges pack.json against the format and the caps.
func validateManifest(man Manifest) []Finding {
	var out []Finding
	add := func(code, detail string) {
		out = append(out, Finding{Code: code, File: "pack.json", Detail: detail})
	}
	if man.Format != FormatV1 {
		add("format_unsupported", fmt.Sprintf("%q, this verifier understands %q", man.Format, FormatV1))
	}
	if !nameRe.MatchString(man.Name) {
		add("name_invalid", fmt.Sprintf("%q: lowercase [a-z0-9-], max %d chars, no leading/trailing hyphen", man.Name, MaxNameLen))
	}
	if man.Version < 1 {
		add("version_invalid", fmt.Sprintf("%d, must be >= 1", man.Version))
	}
	if strings.TrimSpace(man.Title) == "" {
		add("title_missing", "pack title is empty")
	}
	if strings.TrimSpace(man.License) == "" {
		add("license_missing", "license is empty (SPDX id, or \"proprietary\")")
	}
	if strings.TrimSpace(man.GeneratedBy) == "" {
		add("generator_missing", "generated_by is empty")
	}
	if !isoRe.MatchString(man.GeneratedAt) {
		add("generated_at_invalid", fmt.Sprintf("%q, want RFC3339 UTC seconds (2026-12-11T16:00:00Z)", man.GeneratedAt))
	}
	if len(man.Blocks) == 0 {
		add("blocks_empty", "a pack holds at least one block")
	}
	if len(man.Blocks) > MaxBlocks {
		add("blocks_too_many", fmt.Sprintf("%d blocks, limit %d (split into two packs)", len(man.Blocks), MaxBlocks))
	}
	want, hashErr := ManifestHash(man.Blocks)
	if hashErr != nil {
		add("manifest_hash_error", hashErr.Error())
	} else if !hex64Re.MatchString(man.ManifestSHA256) || man.ManifestSHA256 != want {
		add("manifest_hash_mismatch", fmt.Sprintf("manifest_sha256 %q does not match the blocks array (%s)", man.ManifestSHA256, want))
	}
	return out
}

// validateBlocks judges the files on disk against the manifest and the format.
// Both directions matter: a file the manifest does not list, and a manifest
// line whose file is missing, are both findings — otherwise a pack could hide
// a block from the importer's completeness check.
func validateBlocks(fsys fs.FS, man Manifest, onDisk []string, symlinks, notRegular map[string]bool) ([]Finding, error) {
	out := entryShapeFindings(man.Blocks)

	inManifest := make(map[string]bool, len(man.Blocks))
	for _, e := range man.Blocks {
		inManifest[e.File] = true
	}
	for _, f := range onDisk {
		if ReservedName(f) {
			out = append(out, Finding{Code: "reserved_name", File: f,
				Detail: "reserved for a later format version — ctx-pack/1 refuses it so a v2 can introduce it without re-reading old packs"})
			continue
		}
		if symlinks[f] {
			// A manifest entry is judged by validateBlock below; only an
			// unlisted symlink is reported here, so each link is one finding.
			if !inManifest[f] {
				out = append(out, Finding{Code: "symlink_refused", File: f,
					Detail: "a symlink can carry a file from outside the pack — ctx-pack/1 carries regular files only"})
			}
			continue
		}
		if notRegular[f] {
			// A manifest entry is judged by validateBlock below; only an
			// unlisted entry is reported here, so each one is one finding.
			if !inManifest[f] {
				out = append(out, Finding{Code: "not_regular_file", File: f,
					Detail: "a pack carries regular files only — a directory, FIFO, device or socket is not a block"})
			}
			continue
		}
		if !inManifest[f] {
			out = append(out, Finding{Code: "file_not_in_manifest", File: f,
				Detail: "file present in the pack but missing from pack.json's blocks array"})
		}
	}

	seenID := map[string]string{}
	seenIdentity := map[string]string{}
	seenFile := map[string]bool{}
	for _, e := range man.Blocks {
		if seenFile[e.File] {
			// Already reported as manifest_duplicate_file; judging the repeat
			// would turn one defect into four findings.
			continue
		}
		seenFile[e.File] = true
		if fileRe.FindStringSubmatch(e.File) == nil {
			// file_path_invalid, already reported by entryShapeFindings.
			continue
		}
		blockFindings, blockErr := validateBlock(fsys, e, symlinks, notRegular, seenID, seenIdentity)
		out = append(out, blockFindings...)
		if blockErr != nil {
			return out, blockErr
		}
	}
	return out, nil
}

// validateBlock checks one manifest line and the file behind it: the file's
// hash, its frontmatter, the caps, its id against the file name, and the id
// and (category, title) uniqueness inside the set being judged. The line's own
// shape (path, hash form, position) is entryShapeFindings'; a caller that
// judges a line without a file behind it runs only that one.
func validateBlock(fsys fs.FS, e ManifestEntry, symlinks, notRegular map[string]bool, seenID, seenIdentity map[string]string) ([]Finding, error) {
	var out []Finding
	match := fileRe.FindStringSubmatch(e.File)
	if match == nil {
		return nil, nil // file_path_invalid, reported by entryShapeFindings
	}
	if symlinks[e.File] {
		return []Finding{{Code: "symlink_refused", File: e.File,
			Detail: "a symlink can carry a file from outside the pack — ctx-pack/1 carries regular files only"}}, nil
	}
	if notRegular[e.File] {
		return []Finding{{Code: "not_regular_file", File: e.File,
			Detail: "a pack carries regular files only — a directory, FIFO, device or socket is not a block"}}, nil
	}
	data, readErr := fs.ReadFile(fsys, e.File)
	if readErr != nil {
		if errors.Is(readErr, fs.ErrNotExist) {
			return append(out, Finding{Code: "file_missing", File: e.File, Detail: readErr.Error()}), nil
		}
		// A permission or I/O error is the environment, not the pack: the CLI
		// turns this into exit 1, the same way an unreadable pack.json does.
		return out, fmt.Errorf("%s: %w", e.File, readErr)
	}
	sum := sha256.Sum256(data)
	if got := hex.EncodeToString(sum[:]); got != e.SHA256 {
		out = append(out, Finding{Code: "hash_mismatch", File: e.File,
			Detail: fmt.Sprintf("file hashes to %s, manifest says %s", got, e.SHA256)})
	}
	// The whole block file must be valid UTF-8. The header
	// decoder used to turn invalid bytes into U+FFFD quietly, so verify passed
	// a pack whose original bytes the JSON import route cannot reproduce:
	// encoding/json replaces them, the written file hashes differently, and the
	// import failed later on the manifest hash. Refuse here with the same
	// frontmatter_invalid finding as the other header character checks.
	if !utf8.Valid(data) {
		return append(out, Finding{Code: "frontmatter_invalid", File: e.File,
			Detail: "block file is not valid UTF-8 — the import carries block files as JSON strings; invalid bytes would be rewritten (U+FFFD) and no longer match the manifest hash"}), nil
	}

	fm, content, parseErr := ParseFrontmatter(data)
	if parseErr == nil {
		for _, f := range validateFrontmatter(fm, content) {
			f.File = e.File
			out = append(out, f)
		}
	} else {
		// A malformed header is a finding about the pack, not an error of the
		// environment; inverted so the linter's nilerr heuristic stays quiet.
		return append(out, Finding{Code: "frontmatter_invalid", File: e.File, Detail: parseErr.Error()}), nil
	}

	if stem := match[2]; fm.ID != stem && !headerHasForbidden(fm.ID) {
		out = append(out, Finding{Code: "id_mismatch", File: e.File,
			Detail: fmt.Sprintf("frontmatter id %q, file name says %q", fm.ID, stem)})
	}
	if prev, ok := seenID[fm.ID]; ok {
		out = append(out, Finding{Code: "duplicate_id", File: e.File,
			Detail: fmt.Sprintf("id %q already used by %s", fm.ID, prev)})
	} else {
		seenID[fm.ID] = e.File
	}
	key := fm.Category + "\x00" + fm.Title
	if prev, ok := seenIdentity[key]; ok {
		out = append(out, Finding{Code: "identity_collision", File: e.File,
			Detail: fmt.Sprintf("(category %q, title %q) already used by %s — the import writes one scope, so one would silently overwrite the other", fm.Category, fm.Title, prev)})
	} else {
		seenIdentity[key] = e.File
	}
	return out, nil
}

// duplicateTopLevelKey reports the first key that appears twice in the root
// object. encoding/json silently keeps the last one, which is the same "two
// readers disagree" class the trailing-data check closes.
func duplicateTopLevelKey(raw []byte) (string, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return "", false
	}
	seen := map[string]bool{}
	for dec.More() {
		keyTok, keyErr := dec.Token()
		if keyErr != nil {
			return "", false
		}
		key, ok := keyTok.(string)
		if !ok {
			return "", false
		}
		if seen[key] {
			return key, true
		}
		seen[key] = true
		var skip json.RawMessage
		if decErr := dec.Decode(&skip); decErr != nil {
			return "", false
		}
	}
	return "", false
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

// listPackFiles walks the pack and returns the block files, every other entry
// that must be judged, and the set of symlinks. WalkDir does not follow a
// symlink, so a link shows up as a non-directory entry and lands here.
func listPackFiles(fsys fs.FS) ([]string, map[string]bool, map[string]bool, error) {
	var files []string
	symlinks := map[string]bool{}
	notRegular := map[string]bool{}
	err := fs.WalkDir(fsys, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type()&fs.ModeSymlink != 0 {
			symlinks[path] = true
			files = append(files, path)
			return nil
		}
		if d.IsDir() {
			if path != "." && path != "blocks" {
				// A directory anywhere else is not part of the format; a
				// directory inside blocks/ is a block slot that is not a file.
				notRegular[path] = true
				files = append(files, path)
			}
			return nil
		}
		if !d.Type().IsRegular() {
			// A FIFO would block ReadFile forever; a device or socket is no
			// block either. Judge it, never open it.
			notRegular[path] = true
			files = append(files, path)
			return nil
		}
		if allowedTopLevel[path] {
			return nil
		}
		files = append(files, path)
		return nil
	})
	if err != nil {
		return nil, nil, nil, err
	}
	sort.Strings(files)
	return files, symlinks, notRegular, nil
}

// ParseFrontmatter splits a block file into its strict header and the content
// bytes. The grammar is flat: "key: value" and "key: [a, b]", nothing else.
func ParseFrontmatter(data []byte) (Frontmatter, []byte, error) {
	header, content, splitErr := splitBlock(string(data))
	if splitErr != nil {
		return Frontmatter{}, nil, splitErr
	}
	fm, parseErr := parseHeader(header)
	if parseErr != nil {
		return Frontmatter{}, nil, parseErr
	}
	return fm, []byte(content), nil
}

// splitBlock cuts a block file into header and content. The closing delimiter
// may be followed by nothing at all (a block with empty content) — slicing that
// case once panicked, and the verifier must never die on an input byte.
func splitBlock(s string) (string, string, error) {
	const open = "---\n"
	if strings.HasPrefix(s, "---\r\n") {
		return "", "", errors.New("CRLF line endings — ctx-pack/1 requires LF")
	}
	if !strings.HasPrefix(s, open) {
		return "", "", errors.New("file does not start with a --- frontmatter line")
	}
	rest := s[len(open):]
	switch {
	case strings.Contains(rest, "\n---\n"):
		end := strings.Index(rest, "\n---\n")
		return rest[:end], rest[end+len("\n---\n"):], nil
	case strings.HasSuffix(rest, "\n---"):
		return rest[:len(rest)-len("\n---")], "", nil
	case strings.Contains(rest, "\n---\r\n"):
		return "", "", errors.New("CRLF line endings — ctx-pack/1 requires LF")
	default:
		return "", "", errors.New("frontmatter is not closed by a --- line")
	}
}

// parseHeader reads the flat key/value header. A lone CR inside the CONTENT is
// the author's text; only the header is line-oriented enough for CR to be an
// error.
func parseHeader(header string) (Frontmatter, error) {
	var fm Frontmatter
	if strings.ContainsRune(header, '\r') {
		return fm, errors.New("CRLF line endings — ctx-pack/1 requires LF")
	}
	seen := map[string]bool{}
	for i, line := range strings.Split(header, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		if strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") {
			return fm, fmt.Errorf("line %d: indented line — nesting is not part of ctx-pack/1", i+1)
		}
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			return fm, fmt.Errorf("line %d: %q is not a \"key: value\" line", i+1, line)
		}
		if key != strings.TrimSpace(key) || !keyRe.MatchString(key) {
			return fm, fmt.Errorf("line %d: %q is not a plain lowercase key — no spaces before the colon, no other characters", i+1, key)
		}
		value = strings.TrimSpace(value)
		// A leading & or * in an UNQUOTED value is YAML anchor or alias syntax,
		// "!!" a type tag. Refusing them is what makes "this is not a YAML
		// parser" true rather than a claim. A quoted value is an explicit
		// string and may start with anything; a plain "!" is legitimate.
		if value != "" && !isQuoted(value) && (value[0] == '&' || value[0] == '*' || strings.HasPrefix(value, "!!")) {
			return fm, fmt.Errorf("line %d: value %q starts with YAML anchor/alias/tag syntax — ctx-pack/1 has none", i+1, value)
		}
		if seen[key] {
			return fm, fmt.Errorf("line %d: duplicate key %q", i+1, key)
		}
		seen[key] = true
		switch key {
		case "id":
			fm.ID = unquote(value)
		case "category":
			fm.Category = unquote(value)
		case "title":
			fm.Title = unquote(value)
		case "type":
			fm.Type = unquote(value)
		case "tags":
			tags, err := parseTags(value)
			if err != nil {
				return fm, fmt.Errorf("line %d: %w", i+1, err)
			}
			fm.Tags = tags
		default:
			return fm, fmt.Errorf("line %d: unknown key %q — ctx-pack/1 has id, category, title, tags, type", i+1, key)
		}
	}
	return fm, nil
}

// parseTags accepts "[a, b]" or "[]"; entries may be double-quoted, and a comma
// inside quotes belongs to the tag rather than splitting it.
func parseTags(v string) ([]string, error) {
	if v == "[]" || v == "" {
		return nil, nil
	}
	if !strings.HasPrefix(v, "[") || !strings.HasSuffix(v, "]") {
		return nil, fmt.Errorf("tags %q: want a bracketed list like [a, b]", v)
	}
	inner := strings.TrimSpace(v[1 : len(v)-1])
	if inner == "" {
		return nil, nil
	}
	var out []string
	var cur strings.Builder
	inQuote, escaped := false, false
	flush := func() error {
		part := strings.TrimSpace(cur.String())
		cur.Reset()
		if part == "" {
			return fmt.Errorf("tags %q: empty entry", v)
		}
		tag := unquote(part)
		if tag == "" {
			return fmt.Errorf("tags %q: empty entry", v)
		}
		out = append(out, tag)
		return nil
	}
	for _, r := range inner {
		switch {
		case escaped:
			cur.WriteRune(r)
			escaped = false
		case r == '\\':
			cur.WriteRune(r)
			escaped = true
		case r == '"':
			inQuote = !inQuote
			cur.WriteRune(r)
		case r == ',' && !inQuote:
			if err := flush(); err != nil {
				return nil, err
			}
		default:
			cur.WriteRune(r)
		}
	}
	if inQuote {
		return nil, fmt.Errorf("tags %q: unterminated quote", v)
	}
	if err := flush(); err != nil {
		return nil, err
	}
	return out, nil
}

func isQuoted(s string) bool {
	return len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"'
}

func unquote(s string) string {
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		if u, err := strconv.Unquote(s); err == nil {
			return u
		}
	}
	return s
}

// validateFrontmatter applies the schema and the store's own caps.
func validateFrontmatter(fm Frontmatter, content []byte) []Finding {
	var out []Finding
	// Header fields are single-line text: a NUL or any other control character
	// (C0, DEL, C1 U+0080–U+009F) or a bidi override/isolate
	// (U+202A–U+202E, U+2066–U+2069) — including one smuggled in through a
	// frontmatter escape like "\u0000" — passes the JSON wire untouched and
	// then makes Postgres reject the row (NUL is illegal in text) or hides
	// text direction in a reader; refuse it here with one stable code.
	idBad := false
	for _, f := range []struct{ field, value string }{
		{"id", fm.ID},
		{"category", fm.Category},
		{"title", fm.Title},
		{"type", fm.Type},
	} {
		if r, bad := firstHeaderControl(f.value); bad {
			if f.field == "id" {
				idBad = true
			}
			out = append(out, Finding{Code: "frontmatter_invalid",
				Detail: fmt.Sprintf("%s carries a forbidden control or bidi character U+%04X", f.field, r)})
		}
	}
	for i, tag := range fm.Tags {
		if r, bad := firstHeaderControl(tag); bad {
			out = append(out, Finding{Code: "frontmatter_invalid",
				Detail: fmt.Sprintf("tag %d carries a forbidden control or bidi character U+%04X", i, r)})
		}
	}
	if !idBad && !idRe.MatchString(fm.ID) {
		out = append(out, Finding{Code: "id_invalid",
			Detail: fmt.Sprintf("%q: lowercase [a-z0-9-], max %d chars", fm.ID, MaxIDLen)})
	}
	if fm.Category == "" {
		out = append(out, Finding{Code: "category_missing", Detail: "category is empty"})
	} else if len(fm.Category) > MaxCategoryBytes {
		out = append(out, Finding{Code: "category_too_long",
			Detail: fmt.Sprintf("%d bytes, limit %d", len(fm.Category), MaxCategoryBytes)})
	}
	if fm.Title == "" {
		out = append(out, Finding{Code: "block_title_missing", Detail: "title is empty"})
	} else if len(fm.Title) > MaxTitleBytes {
		out = append(out, Finding{Code: "block_title_too_long",
			Detail: fmt.Sprintf("%d bytes, limit %d", len(fm.Title), MaxTitleBytes)})
	}
	for i, tag := range fm.Tags {
		if len(tag) > MaxTagBytes {
			out = append(out, Finding{Code: "tag_too_long",
				Detail: fmt.Sprintf("tag %d is %d bytes, limit %d per tag", i, len(tag), MaxTagBytes)})
		}
	}
	if len(fm.Type) > MaxTypeBytes {
		out = append(out, Finding{Code: "type_too_long",
			Detail: fmt.Sprintf("%d bytes, limit %d", len(fm.Type), MaxTypeBytes)})
	}
	if len(content) > MaxBlockBytes {
		out = append(out, Finding{Code: "content_too_large",
			Detail: fmt.Sprintf("%d bytes, limit %d (the store's own content cap)", len(content), MaxBlockBytes)})
	}
	if strings.ContainsRune(string(content), 0) {
		out = append(out, Finding{Code: "content_nul", Detail: "content carries a NUL byte"})
	}
	return out
}

// firstHeaderControl returns the first forbidden header character: a C0
// control or DEL, a C1 control (U+0080–U+009F), or a bidi override/isolate
// (U+202A–U+202E, U+2066–U+2069). Content is not judged here: tabs, newlines
// and any other Unicode text are legitimate block Markdown.
func firstHeaderControl(s string) (rune, bool) {
	for _, r := range s {
		switch {
		case r < 0x20 || r == 0x7f:
			return r, true
		case r >= 0x80 && r <= 0x9f:
			return r, true
		case r >= 0x202a && r <= 0x202e:
			return r, true
		case r >= 0x2066 && r <= 0x2069:
			return r, true
		}
	}
	return 0, false
}

// headerHasForbidden reports whether s carries a forbidden header character.
func headerHasForbidden(s string) bool {
	_, bad := firstHeaderControl(s)
	return bad
}

// ReservedName reports whether a top-level pack entry is reserved for a later
// version. Verify refuses such entries; the importer calls this too.
func ReservedName(name string) bool {
	return reserved[strings.TrimSuffix(name, "/")]
}

// IsValidName reports whether a pack name fits the scope rule.
func IsValidName(name string) bool { return nameRe.MatchString(name) }
