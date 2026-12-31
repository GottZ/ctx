package packfmt

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"
)

// BlockFile is the block file of fm and content: the header in the one
// spelling the verifier takes, then the content byte for byte. A line whose
// field is empty is left out, except category and title, which every block
// has; a tag list without a tag is left out as well.
func BlockFile(fm Frontmatter, content []byte) []byte {
	var b bytes.Buffer
	fmt.Fprintf(&b, "---\nid: %s\ncategory: %s\ntitle: %s\n", fm.ID, headerText(fm.Category, false), headerText(fm.Title, false))
	if len(fm.Tags) > 0 {
		tags := make([]string, len(fm.Tags))
		for i, tag := range fm.Tags {
			tags[i] = headerText(tag, true)
		}
		fmt.Fprintf(&b, "tags: [%s]\n", strings.Join(tags, ", "))
	}
	for _, line := range [][2]string{
		{"type", fm.Type}, {"sensitivity", fm.Sensitivity},
		{"created_at", fm.CreatedAt}, {"updated_at", fm.UpdatedAt}, {"parent", fm.Parent},
	} {
		if line[1] != "" {
			fmt.Fprintf(&b, "%s: %s\n", line[0], line[1])
		}
	}
	if fm.Metadata != nil {
		b.WriteString("metadata: ")
		b.Write(EscapeLine(fm.Metadata))
		b.WriteByte('\n')
	}
	b.WriteString("---\n")
	b.Write(content)
	return b.Bytes()
}

// EscapeLine returns JSON text with every character that stands raw in no
// header line and no link line (isHeaderControl) written as \u and four
// lowercase hex digits. In JSON such a character stands inside a string only,
// where the escape names the same character; an encoder that writes compact
// JSON leaves DEL, the C1 controls and the bidi characters raw, and
// PostgreSQL's jsonb does too.
func EscapeLine(raw []byte) []byte {
	if _, found := firstHeaderControl(string(raw)); !found {
		return raw
	}
	var b bytes.Buffer
	for len(raw) > 0 {
		r, size := utf8.DecodeRune(raw)
		if isHeaderControl(r) && (r != utf8.RuneError || size != 1) {
			fmt.Fprintf(&b, `\u%04x`, r)
		} else {
			b.Write(raw[:size])
		}
		raw = raw[size:]
	}
	return b.Bytes()
}

// LinkLine is the line of links.jsonl for link, with its line feed.
func LinkLine(link Link) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(link); err != nil {
		return nil, err
	}
	return append(EscapeLine(bytes.TrimSuffix(b.Bytes(), []byte("\n"))), '\n'), nil
}

// Writer writes one pack directory. The files go into a directory beside the
// target, "<out>.tmp-<pid>"; Finish writes pack.json last, checks the whole
// tree with Verify and only then renames it to the target, so the target
// either does not exist or is a pack this package calls consistent. Every
// path goes through one root handle on the parent directory.
//
// It is the one way a pack is finished: the command line, and whatever else
// receives the blocks and links of an export, hands them to a Writer.
type Writer struct {
	root      *os.Root
	base, tmp string
	created   bool
	done      bool
	private   bool
	alive     func() error
	entries   []ManifestEntry
	ids       map[string]bool
	links     *os.File
	linksHash hash.Hash
}

// NewWriter prepares a pack at outPath, which must not exist; its parent
// must. Nothing is created before the first block.
func NewWriter(outPath string) (*Writer, error) {
	abs, err := filepath.Abs(outPath)
	if err != nil {
		return nil, fmt.Errorf("resolve %s: %w", outPath, err)
	}
	base, parent := filepath.Base(abs), filepath.Dir(abs)
	if base == "." || base == string(filepath.Separator) {
		return nil, fmt.Errorf("%s is not a directory name", outPath)
	}
	root, err := os.OpenRoot(parent)
	if err != nil {
		return nil, fmt.Errorf("open the parent of %s: %w", outPath, err)
	}
	w := &Writer{root: root, base: base, tmp: fmt.Sprintf("%s.tmp-%d", base, os.Getpid()), ids: map[string]bool{}}
	for _, name := range []string{w.base, w.tmp} {
		if _, statErr := root.Lstat(name); statErr == nil {
			_ = root.Close()
			return nil, fmt.Errorf("%s already exists", filepath.Join(parent, name))
		} else if !errors.Is(statErr, fs.ErrNotExist) {
			_ = root.Close()
			return nil, statErr
		}
	}
	return w, nil
}

// Private makes the pack its user's alone: its directories are created
// 0700 and its files 0600, whatever the umask would leave of more. It is for
// a pack whose ceiling is above public, and is called before the first block.
// Without it the modes are what the umask leaves of 0755 and 0644.
func (w *Writer) Private() { w.private = true }

func (w *Writer) modes() (dir, file fs.FileMode) {
	if w.private {
		return 0o700, 0o600
	}
	return 0o755, 0o644
}

func (w *Writer) ensure() error {
	if w.created {
		return nil
	}
	dir, _ := w.modes()
	if err := w.root.Mkdir(w.tmp, dir); err != nil {
		return err
	}
	w.created = true
	return w.root.Mkdir(w.tmp+"/"+blocksDir, dir)
}

func (w *Writer) writeFile(name string, data []byte) error {
	path := w.tmp + "/" + name
	// No mode is forced: the umask narrows what modes names, so a user who
	// keeps their files to themselves keeps a public pack so as well.
	_, file := w.modes()
	return w.root.WriteFile(path, data, file)
}

// AddBlock writes one block file. The order of the calls is the order of the
// blocks in the pack. A second block with an id is an error: the file name is
// the id.
func (w *Writer) AddBlock(fm Frontmatter, content []byte) error {
	if !uuidRe.MatchString(fm.ID) {
		return fmt.Errorf("block id %.100q is not a lowercase UUID", fm.ID)
	}
	if w.ids[fm.ID] {
		return fmt.Errorf("block %s twice", fm.ID)
	}
	if err := w.ensure(); err != nil {
		return err
	}
	data := BlockFile(fm, content)
	file := blocksDir + "/" + fm.ID + ".md"
	if err := w.writeFile(file, data); err != nil {
		return err
	}
	sum := sha256.Sum256(data)
	w.ids[fm.ID] = true
	w.entries = append(w.entries, ManifestEntry{File: file, SHA256: hex.EncodeToString(sum[:])})
	return nil
}

// AddLink appends one line to links.jsonl, which exists once a link was added.
func (w *Writer) AddLink(link Link) error {
	line, err := LinkLine(link)
	if err != nil {
		return err
	}
	if w.links == nil {
		if err := w.ensure(); err != nil {
			return err
		}
		_, file := w.modes()
		f, err := w.root.OpenFile(w.tmp+"/"+linksFile, os.O_WRONLY|os.O_CREATE|os.O_EXCL, file)
		if err != nil {
			return err
		}
		w.links, w.linksHash = f, sha256.New()
	}
	w.linksHash.Write(line)
	_, err = w.links.Write(line)
	return err
}

// Finish writes pack.json from man, of which it sets the format, the block
// list and the hashes itself, verifies the tree and renames it into place. A
// pack without a block is an error: the format has none. The report is the
// verifier's; with findings in it the error says so and nothing is renamed.
func (w *Writer) Finish(man Manifest) (Report, error) {
	if len(w.entries) == 0 {
		return Report{}, errors.New("no block to write: a pack has at least one")
	}
	man.Format, man.Blocks, man.LinksSHA256 = FormatV1, w.entries, ""
	if w.links != nil {
		if err := w.links.Close(); err != nil {
			return Report{}, err
		}
		w.links, man.LinksSHA256 = nil, hex.EncodeToString(w.linksHash.Sum(nil))
	}
	sum, err := ManifestHash(man)
	if err != nil {
		return Report{}, err
	}
	man.ManifestSHA256 = sum
	raw, err := json.MarshalIndent(man, "", "  ")
	if err != nil {
		return Report{}, err
	}
	if err := w.writeFile(manifestFile, append(raw, '\n')); err != nil {
		return Report{}, err
	}
	sub, err := w.root.OpenRoot(w.tmp)
	if err != nil {
		return Report{}, err
	}
	fsys := sub.FS()
	if w.alive != nil {
		fsys = aliveFS{fsys: fsys, alive: w.alive}
	}
	rep, err := Verify(fsys, Limits{})
	if closeErr := sub.Close(); err == nil {
		err = closeErr
	}
	// A caller that was told to stop gets no pack, and its own error: the
	// verifier ended on a file it was not given, which is no finding about
	// the pack.
	if w.alive != nil {
		if aliveErr := w.alive(); aliveErr != nil {
			return rep, aliveErr
		}
	}
	if err != nil {
		return rep, fmt.Errorf("verify the written pack: %w", err)
	}
	if !rep.OK() {
		return rep, fmt.Errorf("the written pack has %d findings, the first: %s", len(rep.Findings), rep.Findings[0])
	}
	if err := w.root.Rename(w.tmp, w.base); err != nil {
		return rep, err
	}
	w.done = true
	return rep, nil
}

// Until has Finish ask alive while it verifies the pack, before every file it
// opens, and once more before the rename: an error from it is Finish's, and
// the target does not appear.
func (w *Writer) Until(alive func() error) { w.alive = alive }

// aliveFS is fsys for as long as alive has no error: the verifier reads a
// pack file by file, so a stop takes effect at the next file.
type aliveFS struct {
	fsys  fs.FS
	alive func() error
}

func (a aliveFS) Open(name string) (fs.File, error) {
	if err := a.alive(); err != nil {
		return nil, err
	}
	return a.fsys.Open(name)
}

// Close releases the writer. Without a Finish that succeeded it removes what
// it wrote.
func (w *Writer) Close() error {
	var err error
	if w.links != nil {
		err = w.links.Close()
		w.links = nil
	}
	if w.created && !w.done {
		if rmErr := w.root.RemoveAll(w.tmp); err == nil {
			err = rmErr
		}
	}
	if closeErr := w.root.Close(); err == nil {
		err = closeErr
	}
	return err
}

// ValidName reports whether name is a pack name: lowercase [a-z0-9-], at most
// MaxNameLen characters, no hyphen at either end.
func ValidName(name string) bool { return nameRe.MatchString(name) }

// Stamp is the one spelling of a block's or a link's time, and whether the
// format has one for t: the years 0001 to 9999.
func Stamp(t time.Time) (string, bool) {
	t = t.UTC()
	if t.Year() < 1 || t.Year() > 9999 {
		return "", false
	}
	return t.Format("2006-01-02T15:04:05.999999Z"), true
}

// TravellingMetadata is the metadata object raw without the top-level keys
// that stay on their instance (LocalMetadataKey). Without such a key it is raw
// itself; with one, the other values keep their bytes. raw that is no JSON
// object is an error.
func TravellingMetadata(raw []byte) ([]byte, error) {
	var object map[string]json.RawMessage
	if err := json.Unmarshal(raw, &object); err != nil || object == nil {
		return nil, errors.New("metadata is not a JSON object")
	}
	local := false
	for key := range object {
		if LocalMetadataKey(key) {
			delete(object, key)
			local = true
		}
	}
	if !local {
		return raw, nil
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(object); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(b.Bytes(), []byte("\n")), nil
}

// LinkFault says why the format has no line for link, "" when it has one: the
// rules of the kind's own keys, as the verifier judges them in a line it
// reads. A writer asks before it writes, so that a row of a store the format
// cannot spell is named by itself and not as a finding of the whole pack.
func LinkFault(link Link) string {
	if link.Kind == KindStructural {
		return structuralFault(link)
	}
	return dreamFault(link)
}

// OneLine reports whether s may stand in a text field of pack.json: it holds
// none of the characters validateManifest refuses there.
func OneLine(s string) bool {
	_, bad := firstManifestForbidden(s)
	return !bad
}
