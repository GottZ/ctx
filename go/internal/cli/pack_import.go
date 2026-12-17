// ctx pack import — the online half of ctx-pack/1: it verifies a pack
// directory offline with the SAME verifier `ctx pack
// verify` runs, then drives the server's three-step window protocol
// (begin → window × N → finish) and prints one line per window.
//
// The offline verify is not a courtesy: the server checks each window against
// the manifest begin stored, but only the CLI sees the whole pack at once (all
// frontmatters, the cross-block (category, title) uniqueness). A pack that
// fails it is refused here, before a single request is sent.
//
// Exit codes: 0 = imported (or a dry run answered) · 1 = refused, failed, or
// finished INCOMPLETE (an incomplete import is not a success: the caller asked
// for the pack to be in the store).
package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/GottZ/ctx/internal/packfmt"
	"github.com/spf13/cobra"
)

// packImportWindowBodyCap is the pack import route's body cap, from the one
// shared definition in packfmt (cmd/ctxd mounts the same constant as the
// route's body limit). Windows are cut by encoded bytes so no request ever
// exceeds it.
const packImportWindowBodyCap = packfmt.MaxImportBodyBytes

// packImportPlanUUID is a fixed-width placeholder for the window template
// while planning before begin: every pack_uuid is a canonical uuid of the same
// 36 bytes, so the encoded template size is exact.
const packImportPlanUUID = "00000000-0000-4000-8000-000000000000"

// packImportWindowBlock is one block file in a window request. Struct field
// order is fixed so encodePackJSON's size is deterministic for window planning.
type packImportWindowBlock struct {
	File    string `json:"file"`
	Content string `json:"content"`
}

// packImportWindowBody is one POST /api/pack/import/window body.
type packImportWindowBody struct {
	PackUUID    string                  `json:"pack_uuid"`
	Window      int                     `json:"window"`
	Blocks      []packImportWindowBlock `json:"blocks"`
	Sensitivity string                  `json:"sensitivity,omitempty"`
}

// packImportBegin is the begin answer the CLI reads.
type packImportBegin struct {
	PackUUID       string `json:"pack_uuid"`
	PackName       string `json:"pack_name"`
	PackVersion    int    `json:"pack_version"`
	ManifestSHA256 string `json:"manifest_sha256"`
	Scope          string `json:"scope"`
	Sensitivity    string `json:"sensitivity"`
	Blocks         int    `json:"blocks"`
	WindowSize     int    `json:"window_size"`
	Windows        int    `json:"windows"`
	DryRun         bool   `json:"dry_run"`
}

// packImportWindowResult is one block's outcome in a window answer.
type packImportWindowResult struct {
	File   string `json:"file"`
	Action string `json:"action"`
	Reason string `json:"reason"`
}

// packImportWindow is the window answer the CLI reads.
type packImportWindow struct {
	Window       int                      `json:"window"`
	WindowsDone  int                      `json:"windows_done"`
	WindowsTotal int                      `json:"windows_total"`
	Results      []packImportWindowResult `json:"results"`
}

// packImportFinish is the finish answer the CLI reads.
type packImportFinish struct {
	State          string `json:"state"`
	WindowsDone    int    `json:"windows_done"`
	WindowsTotal   int    `json:"windows_total"`
	BlocksPresent  int    `json:"blocks_present"`
	BlocksExpected int    `json:"blocks_expected"`
	BlocksArchived int    `json:"blocks_archived"`
	Reason         string `json:"reason"`
}

func packImportCmd(getClient func() (*Client, error)) *cobra.Command {
	var (
		scope              string
		sensitivity        string
		dryRun             bool
		confirmVersionJump bool
		adoptNewIdentity   bool
	)
	cmd := &cobra.Command{
		Use:   "import <dir> --scope <tenant-slug>:pack-<name>",
		Short: "Import a ctx-pack/1 directory into its pack scope (begin/window/finish)",
		Long: "Verifies the directory with the same verifier `ctx pack verify` runs, then\n" +
			"imports it in windows: begin accepts the manifest and binds the pack identity,\n" +
			"each window writes at most one batch of blocks, finish answers whether the pack\n" +
			"is complete. Every imported block carries the server-owned pack mark and type\n" +
			"`pack`: it is untrusted foreign text, not knowledge, and no client write can\n" +
			"overwrite it afterwards.\n\n" +
			"The scope must already exist, be writable to this key and be named\n" +
			"<tenant-slug>:pack-<name> — the import never creates a scope. The sensitivity\n" +
			"is the operator's: --sensitivity, or the instance default\n" +
			"(pool.default_block_sensitivity); begin binds it and every window of this\n" +
			"import writes at that level.\n\n" +
			"A version only moves forward: a downgrade is refused 409 version_regression,\n" +
			"a version jump over one needs --confirm-version-jump, and a version accepted\n" +
			"with one manifest is immutable (a new manifest is a new version). If the\n" +
			"pack's identity is ambiguous in the scope, --adopt-new-identity rotates the\n" +
			"pack_uuid and archives the old blocks in the same transaction.\n\n" +
			"Exit codes: 0 imported (or dry run answered) · 1 refused, failed, or the\n" +
			"finish answered incomplete.",
		Example: `  ctx pack import ./infra-runbooks --scope default:pack-infra-runbooks
  ctx pack import ./infra-runbooks --scope default:pack-infra-runbooks --sensitivity internal
  ctx pack import ./infra-runbooks --scope default:pack-infra-runbooks --dry-run
  ctx pack import ./v2 --scope default:pack-infra-runbooks --confirm-version-jump`,
		Args: cobra.ExactArgs(1),
		// A refusal prints the findings, a failure the server's reason: a usage
		// block after either is noise.
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			return packImportRun(cmd, args[0], scope, sensitivity, dryRun,
				confirmVersionJump, adoptNewIdentity, getClient)
		},
	}
	cmd.Flags().StringVar(&scope, "scope", "", "target scope, \"<tenant-slug>:pack-<name>\" (must exist; required)")
	cmd.Flags().StringVar(&sensitivity, "sensitivity", "", "sensitivity of every imported block: credentials|personal|internal|public (default: pool.default_block_sensitivity)")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "verify and ask the server what the import would cost — writes nothing")
	cmd.Flags().BoolVar(&confirmVersionJump, "confirm-version-jump", false, "confirm a version jump of more than one version (else begin answers 409 version_jump)")
	cmd.Flags().BoolVar(&adoptNewIdentity, "adopt-new-identity", false, "rotate the bound pack_uuid: archive the old blocks and import under a fresh identity (else 409 pack_identity_mismatch)")
	if err := cmd.MarkFlagRequired("scope"); err != nil {
		// MarkFlagRequired only fails on a flag name that does not exist, and
		// the flag was just registered.
		panic(err)
	}
	return cmd
}

// packImportRun is the command body, one step per function: the offline verify,
// the begin body, begin, the windows, the finish. Each step returns the error
// the command exits with, so a failure at any point names the step it happened
// in.
func packImportRun(cmd *cobra.Command, dir, scope, sensitivity string, dryRun, confirmVersionJump, adoptNewIdentity bool,
	getClient func() (*Client, error),
) error {
	out, errOut := cmd.OutOrStdout(), cmd.ErrOrStderr()
	man, err := packImportVerify(dir, errOut)
	if err != nil {
		return err
	}
	c, err := getClient()
	if err != nil {
		return exitErr(1, "pack import: %v", err)
	}
	if dryRun {
		head, err := packImportHead(dir, scope, sensitivity, true, confirmVersionJump, adoptNewIdentity)
		if err != nil {
			return err
		}
		begin, err := packImportDoBegin(c, head)
		if err != nil {
			return err
		}
		if err := writePackImportBegin(out, begin); err != nil {
			return err
		}
		if _, err := fmt.Fprintf(out, "dry-run: nothing written — run again without --dry-run to import\n"); err != nil {
			return exitErr(1, "pack import: write summary: %v", err)
		}
		return nil
	}
	// A dry-run begin writes nothing and answers the server's window_size; the
	// CLI plans its byte-bounded windows from the verified files BEFORE the
	// real begin and sends their count as `windows`, so a pack whose encoded
	// blocks need more windows than the block-count plan can never write an
	// open import row it then cannot satisfy.
	probeHead, err := packImportHead(dir, scope, sensitivity, true, confirmVersionJump, adoptNewIdentity)
	if err != nil {
		return err
	}
	probe, err := packImportDoBegin(c, probeHead)
	if err != nil {
		return err
	}
	if probe.WindowSize <= 0 || probe.Windows <= 0 {
		return exitErr(1, "pack import: begin answered window_size=%d windows=%d", probe.WindowSize, probe.Windows)
	}
	plan, err := packImportPlanWindows(dir, man, probe.WindowSize, packImportPlanUUID, sensitivity)
	if err != nil {
		return exitErr(1, "pack import: %v", err)
	}
	head, err := packImportHead(dir, scope, sensitivity, false, confirmVersionJump, adoptNewIdentity)
	if err != nil {
		return err
	}
	head["windows"] = len(plan)
	begin, err := packImportDoBegin(c, head)
	if err != nil {
		return err
	}
	// The real begin has already written (or re-opened) the import row; if
	// its batch cap differs from the probe, every window of the plan is sized
	// for the wrong cap (a 413 size_cap would fail after the row exists).
	// Abort before the first window and say that a fresh run heals:
	// the re-begin of the same version resets windows_done, the blocks
	// already written are unchanged, and the new probe plans against the
	// current cap.
	if begin.WindowSize != probe.WindowSize {
		return exitErr(1, "pack import: window_size drifted between probe (%d blocks) and begin (%d blocks) — the server's batch cap changed, aborting before the first window; a fresh run re-plans against the current cap and heals this import (same version, already written blocks are unchanged)",
			probe.WindowSize, begin.WindowSize)
	}
	if begin.Windows != len(plan) {
		return exitErr(1, "pack import: begin planned %d window(s) of at most %d blocks, but the byte-bounded plan needs %d under the %d-byte body cap — the server did not accept the window count",
			begin.Windows, begin.WindowSize, len(plan), packfmt.MaxImportBodyBytes)
	}
	if err := writePackImportBegin(out, begin); err != nil {
		return err
	}
	if err := packImportWindows(c, dir, begin, plan, sensitivity, out, errOut); err != nil {
		return err
	}
	return packImportDoFinish(c, begin.PackUUID, out)
}

// writePackImportBegin prints the begin summary line.
func writePackImportBegin(out io.Writer, begin packImportBegin) error {
	if _, err := fmt.Fprintf(out, "begin: pack %s v%d, %d blocks, %d windows of %d — pack_uuid %s\n",
		begin.PackName, begin.PackVersion, begin.Blocks, begin.Windows, begin.WindowSize, begin.PackUUID); err != nil {
		return exitErr(1, "pack import: write summary: %v", err)
	}
	return nil
}

// packImportVerify is the offline half: the SAME verifier `ctx pack verify`
// runs, over the whole pack, BEFORE the first request. The server re-checks
// every window; what needs the whole pack at once (all frontmatters, the
// cross-block (category, title) uniqueness) can only be seen here.
func packImportVerify(dir string, errOut io.Writer) (packfmt.Manifest, error) {
	info, err := os.Stat(dir)
	if err != nil {
		return packfmt.Manifest{}, exitErr(1, "pack import: %v", err)
	}
	if !info.IsDir() {
		return packfmt.Manifest{}, exitErr(1, "pack import: %s is not a directory", dir)
	}
	rep, err := packfmt.Verify(os.DirFS(dir))
	if err != nil {
		return packfmt.Manifest{}, exitErr(1, "pack import: %v", err)
	}
	if !rep.OK() {
		for _, f := range rep.Findings {
			if _, writeErr := fmt.Fprintln(errOut, "  "+f.String()); writeErr != nil {
				return packfmt.Manifest{}, exitErr(1, "pack import: write report: %v", writeErr)
			}
		}
		return packfmt.Manifest{}, exitErr(1,
			"pack import: %s v%d is not a valid pack (%d findings) — run `ctx pack verify %s`",
			rep.Name, rep.Version, len(rep.Findings), dir)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "pack.json"))
	if err != nil {
		return packfmt.Manifest{}, exitErr(1, "pack import: read pack.json: %v", err)
	}
	var man packfmt.Manifest
	if err := json.Unmarshal(raw, &man); err != nil {
		return packfmt.Manifest{}, exitErr(1, "pack import: pack.json is not JSON: %v", err)
	}
	return man, nil
}

// packImportHead is the begin body: the pack.json head itself (flat: format,
// name, version, …) plus the two values the format does not carry (rule 7) —
// the scope and the operator's sensitivity.
func packImportHead(dir, scope, sensitivity string, dryRun, confirmVersionJump, adoptNewIdentity bool) (map[string]any, error) {
	raw, err := os.ReadFile(filepath.Join(dir, "pack.json"))
	if err != nil {
		return nil, exitErr(1, "pack import: read pack.json: %v", err)
	}
	var head map[string]any
	if err := json.Unmarshal(raw, &head); err != nil {
		return nil, exitErr(1, "pack import: pack.json is not JSON: %v", err)
	}
	head["scope"] = scope
	head["dry_run"] = dryRun
	if sensitivity != "" {
		head["sensitivity"] = sensitivity
	}
	if confirmVersionJump {
		head["confirm_version_jump"] = true
	}
	if adoptNewIdentity {
		head["adopt_new_identity"] = true
	}
	return head, nil
}

// packImportDoBegin posts the head and reads the plan back.
func packImportDoBegin(c *Client, head map[string]any) (packImportBegin, error) {
	resp, err := c.postPackJSON("pack/import/begin", head)
	if err != nil {
		return packImportBegin{}, exitErr(1, "pack import: begin: %v", err)
	}
	var begin packImportBegin
	if err := json.Unmarshal(resp, &begin); err != nil || begin.PackUUID == "" {
		// A refusal (or an unexpected body): the envelope's reason is the
		// message, and the caller exits 1 with it.
		return packImportBegin{}, packAccessErr(checkEnvelope(resp, envelopeRequired))
	}
	if err := packAccessErr(checkEnvelope(resp, envelopeRequired)); err != nil {
		return packImportBegin{}, err
	}
	return begin, nil
}

// packImportWindows sends the windows in manifest order and prints one line
// per window; a refused block names its reason on stderr. The byte-bounded
// boundaries were planned before begin and their count is bound into begin's
// windows_total; the plan carries the same manifest entries the send encodes.
func packImportWindows(c *Client, dir string, begin packImportBegin, windows [][]packfmt.ManifestEntry,
	sensitivity string, out, errOut io.Writer,
) error {
	for i, entries := range windows {
		win, err := packImportSendWindow(c, dir, begin.PackUUID, i, entries, sensitivity)
		if err != nil {
			return exitErr(1, "pack import: window %d: %v", i, err)
		}
		counts := map[string]int{}
		for _, r := range win.Results {
			counts[r.Action]++
			if r.Action == "refused" {
				if _, writeErr := fmt.Fprintf(errOut, "  refused: %s (%s)\n", r.File, r.Reason); writeErr != nil {
					return exitErr(1, "pack import: write report: %v", writeErr)
				}
			}
		}
		line := fmt.Sprintf("window %d/%d: %d blocks — %d created, %d updated, %d unchanged",
			win.Window+1, win.WindowsTotal, len(win.Results),
			counts["created"], counts["updated"], counts["unchanged"])
		if counts["reactivated"] > 0 {
			line += fmt.Sprintf(", %d reactivated", counts["reactivated"])
		}
		if counts["refused"] > 0 {
			line += fmt.Sprintf(", %d refused", counts["refused"])
		}
		if _, err := fmt.Fprintln(out, line); err != nil {
			return exitErr(1, "pack import: write summary: %v", err)
		}
	}
	return nil
}

// packImportPlanWindows cuts the manifest into contiguous windows bounded by
// BOTH the server's window_size blocks and the encoded JSON body staying at or
// below packImportWindowBodyCap. It runs before begin with the window_size a
// dry-run begin answered and a fixed-width uuid placeholder (every uuid is 36
// bytes); the resulting count is sent as begin's `windows` and the server
// validates ceil(blocks/window_size) <= windows <= blocks.
func packImportPlanWindows(dir string, man packfmt.Manifest, windowSize int, packUUID, sensitivity string,
) ([][]packfmt.ManifestEntry, error) {
	if windowSize <= 0 {
		return nil, fmt.Errorf("begin answered window_size=%d", windowSize)
	}
	if len(man.Blocks) == 0 {
		return nil, fmt.Errorf("pack has no blocks")
	}
	blockLens := make([]int, len(man.Blocks))
	for i, e := range man.Blocks {
		data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(e.File)))
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", e.File, err)
		}
		encoded, err := encodePackJSON(packImportWindowBlock{File: e.File, Content: string(data)})
		if err != nil {
			return nil, fmt.Errorf("encode %s: %w", e.File, err)
		}
		blockLens[i] = len(encoded)
	}
	var windows [][]packfmt.ManifestEntry
	for i := 0; i < len(man.Blocks); {
		idx := len(windows)
		tpl, err := encodePackJSON(packImportWindowBody{
			PackUUID:    packUUID,
			Window:      idx,
			Blocks:      []packImportWindowBlock{},
			Sensitivity: sensitivity,
		})
		if err != nil {
			return nil, fmt.Errorf("encode window template: %w", err)
		}
		// The template's [] costs 2 bytes; every block adds its JSON plus the
		// one-byte comma between array elements.
		budget := packImportWindowBodyCap - (len(tpl) - 2)
		used := 0
		var cur []packfmt.ManifestEntry
		for i < len(man.Blocks) && len(cur) < windowSize {
			extra := blockLens[i]
			if len(cur) > 0 {
				extra++
			}
			if used+extra > budget {
				if len(cur) == 0 {
					return nil, fmt.Errorf("block %s encodes to %d bytes and alone cannot fit the %d-byte window cap",
						man.Blocks[i].File, blockLens[i], packImportWindowBodyCap)
				}
				break
			}
			cur = append(cur, man.Blocks[i])
			used += extra
			i++
		}
		if len(cur) == 0 {
			return nil, fmt.Errorf("window %d cannot hold a block within the %d-byte body cap", idx, packImportWindowBodyCap)
		}
		windows = append(windows, cur)
	}
	return windows, nil
}

// packImportSendWindow sends one window: the files' bytes, the identity and the
// operator's level. The body is encoded without HTML escaping so '<', '>' and
// '&' cost one byte each rather than six, and its final length is re-checked
// against the route cap before any write leaves the CLI.
func packImportSendWindow(c *Client, dir, uuid string, idx int, entries []packfmt.ManifestEntry,
	sensitivity string,
) (packImportWindow, error) {
	blocks := make([]packImportWindowBlock, 0, len(entries))
	for _, e := range entries {
		data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(e.File)))
		if err != nil {
			return packImportWindow{}, fmt.Errorf("read %s: %w", e.File, err)
		}
		blocks = append(blocks, packImportWindowBlock{File: e.File, Content: string(data)})
	}
	body := packImportWindowBody{
		PackUUID:    uuid,
		Window:      idx,
		Blocks:      blocks,
		Sensitivity: sensitivity,
	}
	data, err := encodePackJSON(body)
	if err != nil {
		return packImportWindow{}, fmt.Errorf("marshal body: %w", err)
	}
	if len(data) > packImportWindowBodyCap {
		return packImportWindow{}, fmt.Errorf("window body is %d bytes, over the %d-byte server cap", len(data), packImportWindowBodyCap)
	}
	resp, err := c.postRaw("pack/import/window", data)
	if err != nil {
		return packImportWindow{}, err
	}
	var win packImportWindow
	if err := json.Unmarshal(resp, &win); err != nil || len(win.Results) == 0 {
		if envErr := checkEnvelope(resp, envelopeRequired); envErr != nil {
			return packImportWindow{}, packAccessErr(envErr)
		}
		return packImportWindow{}, fmt.Errorf("the server answered no results: %s", truncateForError(resp))
	}
	if err := packAccessErr(checkEnvelope(resp, envelopeRequired)); err != nil {
		return packImportWindow{}, err
	}
	return win, nil
}

// packImportFinish asks for the verdict and maps it onto the exit code: an
// incomplete import is not a success — the caller asked for the pack to be in
// the store.
func packImportDoFinish(c *Client, uuid string, out io.Writer) error {
	resp, err := c.postPackJSON("pack/import/finish", map[string]any{"pack_uuid": uuid})
	if err != nil {
		return exitErr(1, "pack import: finish: %v", err)
	}
	var fin packImportFinish
	if err := json.Unmarshal(resp, &fin); err != nil || fin.State == "" {
		return packAccessErr(checkEnvelope(resp, envelopeRequired))
	}
	if err := packAccessErr(checkEnvelope(resp, envelopeRequired)); err != nil {
		return err
	}
	if fin.State != "complete" {
		if _, err := fmt.Fprintf(out, "finish: %s — %d of %d blocks, %d of %d windows (%s)\n",
			fin.State, fin.BlocksPresent, fin.BlocksExpected, fin.WindowsDone, fin.WindowsTotal, fin.Reason); err != nil {
			return exitErr(1, "pack import: write summary: %v", err)
		}
		return exitErr(1, "pack import: the import is incomplete — %s", fin.Reason)
	}
	if fin.BlocksArchived > 0 {
		if _, err := fmt.Fprintf(out, "finish: complete — %d of %d blocks, %d of %d windows, %d archived\n",
			fin.BlocksPresent, fin.BlocksExpected, fin.WindowsDone, fin.WindowsTotal, fin.BlocksArchived); err != nil {
			return exitErr(1, "pack import: write summary: %v", err)
		}
		return nil
	}
	if _, err := fmt.Fprintf(out, "finish: complete — %d of %d blocks, %d of %d windows\n",
		fin.BlocksPresent, fin.BlocksExpected, fin.WindowsDone, fin.WindowsTotal); err != nil {
		return exitErr(1, "pack import: write summary: %v", err)
	}
	return nil
}

// encodePackJSON encodes v with HTML escaping OFF and without the Encoder's
// trailing newline. '<' (a routine character in Markdown and shell snippets)
// would otherwise become \u003c, tripling the wire size and pushing a legal
// 100×50 KB pack over the 10 MiB route cap.
func encodePackJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	b := buf.Bytes()
	if n := len(b); n > 0 && b[n-1] == '\n' {
		b = b[:n-1]
	}
	return b, nil
}

// postPackJSON posts a body through encodePackJSON (no HTML escaping) on the
// client's shared POST transport (postRaw).
func (c *Client) postPackJSON(endpoint string, body any) ([]byte, error) {
	data, err := encodePackJSON(body)
	if err != nil {
		return nil, fmt.Errorf("marshal body: %w", err)
	}
	return c.postRaw(endpoint, data)
}
