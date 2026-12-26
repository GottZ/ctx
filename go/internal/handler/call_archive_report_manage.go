package handler

import (
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/callarchive/record"
	"github.com/GottZ/ctx/internal/store"
)

// callArchiveReportSpec is the data of `manage call-archive-report` (#698).
// Unknown fields are refused: a misspelt one would leave files out of the
// answer without a word.
type callArchiveReportSpec struct {
	TenantID   oneOrMore  `json:"tenant_id"`
	Scope      oneOrMore  `json:"scope"`
	APIKeyID   oneOrMore  `json:"api_key_id"`
	ConsumerID oneOrMore  `json:"consumer_id"`
	BlockID    oneOrMore  `json:"block_id"`
	Since      *time.Time `json:"since"`
	Until      *time.Time `json:"until"`
}

// oneOrMore is a string or a list of strings; null counts as not sent.
type oneOrMore []string

func (v *oneOrMore) UnmarshalJSON(raw []byte) error {
	if string(raw) == "null" {
		return nil
	}
	var one string
	if json.Unmarshal(raw, &one) == nil {
		*v = oneOrMore{one}
		return nil
	}
	return json.Unmarshal(raw, (*[]string)(v))
}

const callArchiveReportHelp = "data payload required: at least one of tenant_id, scope, api_key_id, consumer_id, block_id (each a value or a list of values; ids are full uuids), since and until (RFC 3339, until exclusive) — unknown fields are refused"

var errReportSpec = errors.New(callArchiveReportHelp)

// question is the spec as the store asks it; ids in the spelling the database
// writes, which is how the index of a file carries them.
func (s callArchiveReportSpec) question() (store.ArchiveQuestion, error) {
	q := store.ArchiveQuestion{Scopes: s.Scope, Since: s.Since, Until: s.Until}
	for _, ids := range []struct {
		from oneOrMore
		to   *[]string
	}{{s.TenantID, &q.TenantIDs}, {s.APIKeyID, &q.APIKeyIDs}, {s.ConsumerID, &q.ConsumerIDs}, {s.BlockID, &q.BlockIDs}} {
		for _, v := range ids.from {
			id, err := uuid.Parse(v)
			if err != nil {
				return q, errReportSpec
			}
			*ids.to = append(*ids.to, id.String())
		}
	}
	for _, scope := range q.Scopes {
		if scope == "" {
			return q, errReportSpec
		}
	}
	asked := len(q.TenantIDs) + len(q.Scopes) + len(q.APIKeyIDs) + len(q.ConsumerIDs) + len(q.BlockIDs)
	if asked == 0 && q.Since == nil && q.Until == nil || q.Since != nil && q.Until != nil && !q.Since.Before(*q.Until) {
		return q, errReportSpec
	}
	return q, nil
}

// handleCallArchiveReport is `manage call-archive-report`: which files of the
// call archive a request for access or erasure has to bring back
// (store.ReportCallArchive). Server admin only: the index of a file names the
// tenants, scopes, keys and blocks of everybody whose calls are in it.
func (h *ManageHandler) handleCallArchiveReport(w http.ResponseWriter, r *http.Request, _ *auth.AuthResult, req manageRequest) {
	var spec callArchiveReportSpec
	var q store.ArchiveQuestion
	err := errReportSpec
	if len(req.Data) > 0 && decodeExact(req.Data, &spec) == nil {
		q, err = spec.question()
	}
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": err.Error()})
		return
	}
	// A question about a caller joins the whole table with the LLM log: its
	// answer may take longer than the server's write deadline, which rolls on
	// while the report works, as a purge's does.
	ka := armQueryKeepalive(r.Context(), w, false)
	defer ka.close()
	report, err := store.ReportCallArchive(r.Context(), h.pool, q)
	if err != nil {
		internalError(ka, r.Context(), "manage: call-archive-report failed", err)
		return
	}
	files := record.KeptFiles()
	for i, u := range report.Unpublished {
		if k, ok := files[u.Attempt]; ok {
			report.Unpublished[i].Kept = &k
		}
	}
	for i := range report.Owed {
		report.Owed[i].Explain(h.archivePacker != nil, files)
	}
	writeJSON(ka, http.StatusOK, map[string]any{"success": true, "action": "call-archive-report", "report": report})
}
