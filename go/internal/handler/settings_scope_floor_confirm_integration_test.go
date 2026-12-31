//go:build integration

package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/settings"
	"github.com/GottZ/ctx/internal/store"
)

// The confirm of pool.scope_sensitivity_floor: the rule of the audit floor
// (TestTenantWideAuditMinDowngrade, TestSensitivityRowRemovedNeedsTheConfirm),
// per scope of the map.
//
//	go test -tags=integration ./internal/handler/ -run TestScopeFloorConfirm -count=1 -v

const sfKey = settings.ScopeFloorKey

// sfWriter is one caller at one level: who writes, with which query, and the
// scope of the row that is.
type sfWriter struct {
	a                 *ssAPI
	pool              *pgxpool.Pool
	who, query, scope string
}

func (w sfWriter) row() string {
	v, _ := scopeRowValue(w.a.t, w.pool, sfKey, w.scope)
	return v
}

// send is a PUT of value, or without one a DELETE.
func (w sfWriter) send(value string, confirm bool) (int, twAnswer, string) {
	w.a.t.Helper()
	method, query, body := http.MethodPut, w.query, any(map[string]any{"value": value, "confirm_sensitivity_downgrade": confirm})
	if value == "" {
		method, body = http.MethodDelete, nil
		query = joinQuery(query, fmt.Sprintf("%s=%t", confirmParam, confirm))
	}
	code, answer := w.a.do(w.who, method, "/api/settings/"+sfKey+query, body)
	var resp twAnswer
	if err := json.Unmarshal([]byte(answer), &resp); err != nil {
		w.a.t.Fatal(err)
	}
	return code, resp, answer
}

// free is a write that needs no confirm and lowers nothing.
func (w sfWriter) free(what, value string) {
	w.a.t.Helper()
	if code, resp, answer := w.send(value, false); code != http.StatusOK || slicesContainsSubstring(resp.Warnings, "lowered") {
		w.a.t.Errorf("%s (%q) without the confirm: %d %s, want 200 and nothing lowered", what, value, code, answer)
	}
}

// refused is a write that is a 422 with text and changes nothing.
func (w sfWriter) refused(what, value, text string) string {
	w.a.t.Helper()
	before := w.row()
	code, _, answer := w.send(value, false)
	var resp struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal([]byte(answer), &resp); err != nil || code != http.StatusUnprocessableEntity || !strings.Contains(resp.Error, text) || !strings.Contains(resp.Error, confirmParam) {
		w.a.t.Errorf("%s (%q) without the confirm: %d %s, want 422 with %q", what, value, code, answer, text)
	}
	if now := w.row(); now != before || before == "" {
		w.a.t.Errorf("%s (%q): the refused write left %q, want %q", what, value, now, before)
	}
	return resp.Error
}

// confirmed is a write with the confirm; lowered is what its warnings say fell,
// "" for nothing.
func (w sfWriter) confirmed(what, value, lowered string) twAnswer {
	w.a.t.Helper()
	code, resp, answer := w.send(value, true)
	said := ""
	for _, warning := range resp.Warnings {
		if strings.Contains(warning, "lowered") {
			said += warning
		}
	}
	want := ""
	if lowered != "" {
		want = sfKey + " lowered " + lowered + " (confirmed)"
	}
	if code != http.StatusOK || said != want {
		w.a.t.Errorf("%s (%q) with the confirm: %d %s, want 200 and the warning %q", what, value, code, answer, want)
	}
	return resp
}

// TestScopeFloorConfirmOnEveryPath: at each level a caller can write the scope
// floor at, a PUT or a DELETE that lowers a scope is a 422 that names the level
// before and after and the command that confirms it, and changes nothing;
// with the confirm it takes effect and says what fell. One that raises, or
// changes no level, goes without.
func TestScopeFloorConfirmOnEveryPath(t *testing.T) {
	a, base := newSSAPI(t)
	tn := a.tenant("ssa")
	home, side := tn.home, tn.side
	floor := func(atHome, atSide string) string {
		m := map[string]string{}
		if atHome != "" {
			m[home] = atHome
		}
		if atSide != "" {
			m[side] = atSide
		}
		b, _ := json.Marshal(m)
		return string(b)
	}
	for _, c := range []struct{ name, who, query, row, flag string }{
		{"the owner at its own scope", tn.owner, "", home, ""},
		{"an admin at its own scope", tn.admin, "", side, ""},
		{"the owner at another scope", tn.owner, "?scope=" + side, side, " --scope " + side},
		{"a server-admin at a tenant's scope", ssOperatorKey, "?scope=" + side, side, " --scope " + side},
		{"a server-admin at _global", ssOperatorKey, "", store.GlobalScope, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := sfWriter{&ssAPI{t: t, router: a.router}, base.pool, c.who, c.query, c.row}
			w.free("the first row", floor("internal", ""))
			w.free("raising one scope and adding one", floor("credentials", "personal"))
			w.free("the same again", floor("credentials", "personal"))

			value := floor("internal", "credentials")
			said := w.refused("lowering one scope and raising the other", value, "lowering "+home+" credentials → internal makes")
			if strings.Contains(said, side+" personal") {
				t.Errorf("the refusal names the raised scope: %s", said)
			}
			if command := "ctx settings set " + sfKey + " '" + value + "'" + c.flag + " --confirm-sensitivity-downgrade"; !strings.Contains(said, command) {
				t.Errorf("the refusal names no command %q: %s", command, said)
			}
			w.refused("leaving a scope out", floor("credentials", ""), "lowering "+side+" personal → no floor makes")
			w.refused("an empty floor", floor("", ""), "lowering "+home+" credentials → no floor, "+side+" personal → no floor makes")
			if got := w.confirmed("lowering one scope", value, home+" credentials → internal"); string(got.Value) != value {
				t.Errorf("in effect after it: %s, want %s", got.Value, value)
			}

			said = w.refused("the removal", "", "removing the row at "+c.row+" lowers "+home+" internal → no floor, "+side+" credentials → no floor, which makes")
			if command := "ctx settings unset " + sfKey + c.flag + " --confirm-sensitivity-downgrade"; !strings.Contains(said, command) {
				t.Errorf("the refusal names no command %q: %s", command, said)
			}
			w.confirmed("the removal", "", home+" internal → no floor, "+side+" credentials → no floor")
			if now := w.row(); now != "" {
				t.Errorf("the confirmed removal left %s", now)
			}

			// A floor of public holds nothing back.
			w.free("a floor of public", floor("public", ""))
			w.free("leaving it out", floor("", ""))
			w.free("the removal of a row that holds nothing", "")
			if code, _, answer := w.send("", false); code != http.StatusNotFound {
				t.Errorf("a DELETE without a row: %d %s, want 404", code, answer)
			}
		})
	}
}

// TestScopeFloorConfirmIsAboutWhatHolds: a level the operator's row at _global
// keeps is not lowered by a tenant's write; the refusal and the warning name the
// level that holds after it. Of a scope the caller does not know they name the
// row's own levels alone. A row of the tenant at another scope that holds the
// level does not lift the confirm, as on the audit floor: it is about what the
// row that is written protects.
func TestScopeFloorConfirmIsAboutWhatHolds(t *testing.T) {
	a, base := newSSAPI(t)
	tn, other := a.tenant("ssa"), a.tenant("ssb")
	is := func(scope, level string) string { return `{"` + scope + `":"` + level + `"}` }
	operator := sfWriter{a, base.pool, ssOperatorKey, "", store.GlobalScope}
	owner := sfWriter{a, base.pool, tn.owner, "", tn.home}
	admin := sfWriter{a, base.pool, tn.admin, "", tn.side}

	operator.free("the operator's floor", is(tn.home, "personal"))
	owner.free("a row above it", is(tn.home, "credentials"))
	owner.refused("a row below it", is(tn.home, "internal"), "lowering "+tn.home+" credentials → personal makes")
	owner.refused("the removal", "", "lowers "+tn.home+" credentials → personal, which")
	if got := owner.confirmed("a row below it", is(tn.home, "internal"), tn.home+" credentials → personal"); !slicesContainsSubstring(got.Warnings, tn.home+" stays personal") {
		t.Errorf("the operator's level is not named: %q", got.Warnings)
	}
	owner.free("a row still lower", is(tn.home, "public"))
	owner.free("its removal", "")

	owner.free("a row", is(tn.home, "credentials"))
	admin.free("the same level at another scope", is(tn.home, "credentials"))
	owner.refused("lowering one of two rows", is(tn.home, "internal"), "lowering "+tn.home+" credentials → personal makes")
	if got := owner.confirmed("lowering one of two rows", is(tn.home, "internal"), ""); !slicesContainsSubstring(got.Warnings, tn.home+" stays credentials (the row at "+tn.side+")") {
		t.Errorf("the row that holds the level is not named: %q", got.Warnings)
	}
	owner.free("its removal", "")
	admin.confirmed("the other row", "", tn.home+" credentials → personal")

	// The operator floors a scope of another tenant.
	operator.confirmed("another floor", is(other.home, "credentials"), tn.home+" personal → no floor")
	owner.free("a row on it", is(other.home, "personal"))
	for _, said := range []string{
		owner.refused("lowering it", is(other.home, "internal"), "lowering "+other.home+" personal → internal makes"),
		owner.refused("removing it", "", "lowers "+other.home+" personal → no floor, which"),
	} {
		if strings.Contains(said, "credentials") {
			t.Errorf("the refusal tells the operator's level of a scope of another tenant: %s", said)
		}
	}
	owner.confirmed("lowering it", is(other.home, "internal"), other.home+" personal → internal")
}

// TestScopeFloorConfirmBesideARowThatCannotBeRead: while a row on the floor
// cannot be read nothing is sent on it, and what it holds is not known, so
// replacing or removing it needs the confirm whatever comes after it. Beside
// one at _global a tenant's row is held against its own levels, and what is
// left without it is not known.
func TestScopeFloorConfirmBesideARowThatCannotBeRead(t *testing.T) {
	a, base := newSSAPI(t)
	tn := a.tenant("ssa")
	breakRow := func(scope string) {
		t.Helper()
		if tag, err := base.pool.Exec(context.Background(), `UPDATE context_settings SET value = '"bogus"' WHERE key = $1 AND scope = $2`, sfKey, scope); err != nil || tag.RowsAffected() != 1 {
			t.Fatal(tag, err)
		}
		if err := settings.Reload(context.Background(), base.pool, base.cfg); err != nil {
			t.Fatal(err)
		}
	}
	operator := sfWriter{a, base.pool, ssOperatorKey, "", store.GlobalScope}
	owner := sfWriter{a, base.pool, tn.owner, "", tn.home}
	high, low := `{"`+tn.home+`":"credentials"}`, `{"`+tn.home+`":"internal"}`
	for _, w := range []sfWriter{owner, operator} {
		stops := "nothing is sent on the scope floor while the row at " + w.scope + " does not take effect; "
		w.free("a row", low)
		breakRow(w.scope)
		w.refused("replacing it", high, stops+"this write replaces it and leaves the floor at "+high)
		w.refused("removing it", "", stops+"removing it leaves the floor at {}")
		w.confirmed("replacing it", high, "")
		breakRow(w.scope)
		w.confirmed("removing it", "", "")
	}

	operator.free("the operator's row", low)
	owner.free("a row", low)
	breakRow(store.GlobalScope)
	owner.free("the same row beside one at _global that cannot be read", low)
	owner.free("a higher one", high)
	owner.refused("a lower one", low, "lowering "+tn.home+" credentials → internal makes")
	breakRow(tn.home)
	owner.refused("replacing one that cannot be read either", high, "nothing is sent on the scope floor while the row at "+tn.home+" does not take effect")
	owner.confirmed("replacing one that cannot be read either", high, "")
	owner.refused("its removal", "", "can be lower once that row is fixed")
	if got := owner.confirmed("its removal", "", ""); len(got.Warnings) != 1 || !strings.Contains(got.Warnings[0], "the row at _global does not take effect") {
		t.Errorf("the removal warns %q, want the row at _global alone", got.Warnings)
	}
}

// TestScopeFloorConfirmBesideAnotherWrite: a write that raises the row after
// the guard read it is not lost to one that needed no confirm for what it saw:
// the answer is a 409 and the raised row stays (as on the audit floor,
// TestSensitivityGuardBesideAnotherWrite).
func TestScopeFloorConfirmBesideAnotherWrite(t *testing.T) {
	a, base := newSSAPI(t)
	ctx := context.Background()
	tn := a.tenant("ssg")
	owner := sfWriter{a, base.pool, tn.owner, "", tn.home}
	raised, _ := json.Marshal(`{"` + tn.home + `":"credentials"}`)
	for _, c := range []struct{ what, value string }{
		{"a PUT of a level above the one it read", `{"` + tn.home + `":"internal"}`},
		{"a DELETE of a row that held nothing", ""},
	} {
		if code, _, answer := owner.send(`{"`+tn.home+`":"public"}`, true); code != http.StatusOK {
			t.Fatalf("%d %s", code, answer)
		}
		tx, err := base.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx) //nolint:errcheck // committed below
		if err := store.UpsertSetting(ctx, tx, sfKey, tn.home, raised, nil); err != nil {
			t.Fatal(err)
		}
		type result struct {
			code   int
			answer string
		}
		done := make(chan result, 1)
		go func() {
			code, _, answer := owner.send(c.value, false)
			done <- result{code, answer}
		}()
		var got result
		answered := false
		for deadline := time.Now().Add(20 * time.Second); !answered; time.Sleep(5 * time.Millisecond) {
			var waiting int
			if err := base.pool.QueryRow(ctx, `SELECT count(*)::int FROM pg_stat_activity
				WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&waiting); err != nil {
				t.Fatal(err)
			}
			if waiting > 0 {
				break
			}
			select {
			case got = <-done:
				answered = true
			default:
			}
			if time.Now().After(deadline) {
				t.Fatal("the request neither waits nor answers")
			}
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if !answered {
			got = <-done
		}
		if got.code != http.StatusConflict || !strings.Contains(got.answer, "changed while the request ran") {
			t.Errorf("%s: %d %s, want 409", c.what, got.code, got.answer)
		}
		if now := owner.row(); now != string(raised) {
			t.Errorf("%s: the row is %q, want the raised one", c.what, now)
		}
	}
}
