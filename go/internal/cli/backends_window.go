// The chat row's context window on the first-run paths (issue #701).
//
// A chat row without a declared window (num_ctx) answers every question with
// `synthesis failed`: the prompt budget refuses a chain member without one
// (promptguard.ErrUndeclaredWindow, decision E10 — no compiled-in guess). The
// seed shorthand and init's ollama/openai branch wrote exactly such rows, and
// init said "ready" over them. Both now ask the row's server for the window it
// runs the chat model with (backend-test probe "window", server-side
// backends.DiscoverWindow) and write it into the row; the seed refuses when
// neither the spec nor the server gives one, init asks the operator — with the
// server's value as the default where there is one, without a default where
// there is none.

package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/GottZ/ctx/internal/backends"
)

// windowAnswer is the "window" object of backend-test probe "window" and
// probe "models" (handler/backends_probe_models.go windowReport).
type windowAnswer struct {
	Declared     int      `json:"declared"`
	Tokens       int      `json:"tokens"`
	Source       string   `json:"source"`
	Reason       string   `json:"reason"`
	Limit        int      `json:"limit"`
	Fallback     int      `json:"fallback"`
	ServedModels []string `json:"served_models"`
	// Auto is the window an openrouter-class row without num_ctx gets per
	// request; absent for every other row, and from a server before it.
	Auto *struct {
		Tokens int    `json:"tokens"`
		Reason string `json:"reason"`
	} `json:"auto"`
}

// settled is windowSettled of a probed row: an openrouter-class row has a
// window per request only where its providers name one (#708).
func (w windowAnswer) settled(providerClass string) bool {
	if w.Auto != nil {
		return w.Declared > 0 || w.Fallback > 0 || w.Auto.Tokens > 0
	}
	return windowSettled(w.Declared, providerClass, w.Fallback)
}

// windowProbeAnswer is the whole answer of probe "window".
type windowProbeAnswer struct {
	Failure string       `json:"failure"`
	Model   string       `json:"model"`
	Check   string       `json:"check"`
	Window  windowAnswer `json:"window"`
}

// plaintextConfirmField is the payload field that confirms a ctx model key
// on a plain http:// base_url (B24). The server's refusal names it.
const plaintextConfirmField = "confirm_plaintext_credential"

// windowProbeRefusal is the server's refusal of the window probe itself: the
// 400 backend-create gives the same row (B24 — a ctx model key on a plain
// http:// base_url without plaintextConfirmField, which its text names).
// Nothing was sent to the row's server, and a window given by hand does not
// get past it: the create refuses the row the same way. Any other 400 — a
// proxy's in front of ctxd — says nothing about the row (#708).
type windowProbeRefusal struct{ reason string }

func (e windowProbeRefusal) Error() string { return e.reason }

// probeWindow asks the server for the window of a chat row: id names a pool
// row, otherwise spec is the unsaved row (the backend-create payload). The
// row's server is asked by ctxd, not by this CLI — the base URL is the one the
// server reaches (`localhost` there is the ctx container). The row's routing
// headers and the operator's confirm of a plaintext model key go along where
// the payload carries them, so the probe reaches the server as the row will
// and the probe and the create judge the key alike.
func probeWindow(c *Client, id string, spec map[string]any) (windowProbeAnswer, error) {
	data := map[string]any{"probe": "window"}
	for _, k := range []string{"base_url", "protocol", "provider_class", "model_map", "api_key_ref", "scope", "name",
		"extra_headers", plaintextConfirmField} {
		if v, ok := spec[k]; ok {
			data[k] = v
		}
	}
	body := map[string]any{"action": "backend-test", "data": data}
	if id != "" {
		body["id"] = id
	}
	resp, status, err := c.Do(http.MethodPost, "/api/manage", body)
	if err != nil {
		return windowProbeAnswer{}, err
	}
	if err := checkEnvelope(resp, envelopeRequired); err != nil {
		if status == http.StatusBadRequest && strings.Contains(err.Error(), plaintextConfirmField) {
			return windowProbeAnswer{}, windowProbeRefusal{reason: err.Error()}
		}
		if err.Error() == "id required" {
			// A server before #701 treats the unknown probe as a plain
			// backend-test without an id.
			return windowProbeAnswer{}, fmt.Errorf("the server cannot read the window of a backend (%w) — an older ctxd than this CLI", err)
		}
		return windowProbeAnswer{}, fmt.Errorf("the window probe was answered with HTTP %d: %w", status, err)
	}
	var out windowProbeAnswer
	if err := json.Unmarshal(resp, &out); err != nil {
		return windowProbeAnswer{}, fmt.Errorf("unparseable window probe response: %s", truncateForError(resp))
	}
	if out.Failure != "" {
		return out, errors.New(out.Failure)
	}
	return out, nil
}

// describeWindowGap says why a server named no window, for a message that
// ends in what to do.
func describeWindowGap(model string, a windowProbeAnswer) string {
	w := a.Window
	var why string
	switch w.Reason {
	case "not_served":
		why = "it does not serve " + model
	case "not_listed":
		why = "it does not list " + model
	case "not_loaded":
		why = "Ollama names a window only for a model it runs, and loading " + model + " did not succeed"
		if a.Check != "" {
			why += " (" + a.Check + ")"
		}
	case "no_field":
		why = "it answers, but names no window for " + model
	case "no_discovery":
		why = "this protocol has no window discovery"
	case windowEndpointsMissing:
		why = "it has no endpoint that names a window (404)"
		if a.Check != "" && a.Check != "ok" {
			why += ", and the chat request for " + model + " failed too (" + a.Check + ")"
		}
	case windowNoAPI:
		why = "it answers 404 to every request, the chat for " + model + " included: the path of the base URL is wrong " +
			"(it ends before /v1, for ollama before /api), or the server knows no " + model
	case "":
		why = "it named none for " + model
	default:
		why = "it did not answer (" + w.Reason + ")"
	}
	if len(w.ServedModels) > 0 {
		// The names come from the model server: no escape sequence of theirs
		// reaches the operator's terminal (#704 review).
		why += "; it serves: " + sanitizeTerminal(strings.Join(w.ServedModels, ", "))
	}
	if w.Limit > 0 {
		why += fmt.Sprintf("; the model allows up to %d tokens", w.Limit)
	}
	return why
}

// windowEndpointsMissing is the window reason of a server that answers 404
// where the window is read (/v1/models and /props on the openai wire): it
// serves no discovery, which says nothing about whether it serves the model.
const windowEndpointsMissing = "http_status_404"

// windowNoAPI is the window reason of a base URL that answers 404 to the
// chat request as well (handler reasonNoAPI): with this base URL the row
// answers nothing, whatever window is given for it.
const windowNoAPI = "no_api"

// windowAskable reports whether a server that named no window leaves only the
// window open: it answered about the model, or has no path that names a
// window and did not fail the chat request that went with the probe (a server
// before #708 sends none). A window for a row that answers nothing is no
// repair; the model probe after it names what is wrong.
func windowAskable(a windowProbeAnswer) bool {
	switch a.Window.Reason {
	case "no_field", "not_listed", "no_discovery":
		return true
	case windowEndpointsMissing:
		return a.Check == "" || a.Check == "ok"
	}
	return false
}

// windowSettled reports whether a chat row needs no window from the
// operator: it declares one, its class resolves one per request (openrouter
// AUTO), or the pool's operator floor plans it.
func windowSettled(declared int, providerClass string, fallback int) bool {
	return declared > 0 || providerClass == backends.ProviderOpenRouter || fallback > 0
}

// askWindowFunc asks the operator for the chat row's window. a is what the
// server said; the answer is the window to declare.
type askWindowFunc func(model string, a windowProbeAnswer) (int, error)

// initAskWindow is init's window question: the server's window as the
// default where it named one, otherwise no default and no empty answer.
func initAskWindow(ask backendsAsk) askWindowFunc {
	return func(model string, a windowProbeAnswer) (int, error) {
		if a.Window.Tokens > 0 {
			return askNumCtx(ask, fmt.Sprintf("  ? Context window of %s in tokens [%d, as its server runs it]: ",
				model, a.Window.Tokens), a.Window.Tokens)
		}
		fmt.Println(indentHint("the server names no context window for " + model + ": " + describeWindowGap(model, a) +
			". Without one every question ends in `synthesis failed`"))
		return askNumCtx(ask, fmt.Sprintf("  ? Context window of %s in tokens: ", model), 0)
	}
}

// askNumCtx reads a positive integer answer. With def > 0 the empty line
// takes def; with def <= 0 there is no default, and an empty line is asked
// again (three tries), never taken. Anything else is an error, not a silent
// fallback: a typo'd window ("100k") would otherwise seed a 100000-token
// prompt budget on a model whose window the operator meant to declare as ten
// times that.
func askNumCtx(ask backendsAsk, question string, def int) (int, error) {
	for range 3 {
		answer := strings.TrimSpace(ask.line(question))
		if answer == "" {
			if def > 0 {
				return def, nil
			}
			fmt.Println(indentHint("a context window is required (tokens, e.g. 32768)"))
			continue
		}
		n, err := strconv.Atoi(answer)
		if err != nil || n <= 0 {
			return 0, fmt.Errorf("context window %q is not a positive integer (tokens, e.g. 100000) — nothing was written", answer)
		}
		return n, nil
	}
	return 0, errors.New("no context window given — nothing was written")
}

// declareChatWindow is init's repair of a pool it finds: the serving chat
// row declares no window (a pool seeded before #701, or by hand). It asks the
// server, asks the operator and writes the answer with backend-update. false
// = the row still declares none (the line says why).
func declareChatWindow(c *Client, ask backendsAsk, row backendRow) bool {
	a, err := probeWindow(c, row.ID, nil)
	if err != nil {
		fmt.Println(indentHint(fmt.Sprintf("%s declares no context window, and its window could not be read: %s", row.Name, firstLine(err))))
		return false
	}
	switch {
	case windowSettled(0, row.ProviderClass, a.Window.Fallback):
		return true
	case a.Window.Tokens == 0 && !windowAskable(a):
		// The server did not answer about the model (unreachable, a model it
		// does not serve or cannot load, a base URL with a wrong path): the
		// probe after this names that. A server without the endpoints that
		// name a window (404) is asked by hand, as a first seed asks it (#704
		// review).
		return false
	}
	model := a.Model
	if model == "" {
		model = "the chat model"
	}
	fmt.Println(indentHint(row.Name + " declares no context window — every question it is asked ends in `synthesis failed`"))
	n, err := initAskWindow(ask)(model, a)
	if err != nil {
		fmt.Println(indentHint(err.Error()))
		return false
	}
	resp, _, err := c.Do(http.MethodPost, "/api/manage", map[string]any{
		"action": "backend-update", "id": row.ID, "data": map[string]any{"num_ctx": n},
	})
	if err == nil {
		err = checkEnvelope(resp, envelopeRequired)
	}
	if err != nil {
		fmt.Println(indentHint(fmt.Sprintf("writing the window of %s failed: %s", row.Name, firstLine(err))))
		return false
	}
	fmt.Println(indentHint(fmt.Sprintf("%s: context window %d tokens declared", row.Name, n)))
	return true
}
