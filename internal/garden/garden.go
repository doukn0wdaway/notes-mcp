package garden

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"unicode/utf8"

	"notes/internal/store"
	"notes/internal/text"
)

const maxActionsCap = 25

const systemPrompt = `You are the gardener for the owner's personal memory. The input is a raw dump and several similar existing records from notes. Break the dump into actions and return only JSON of the form {"actions":[...]}.

Actions:
- {"type":"fact","subject":"...","text":"..."} — a new durable fact: will survive a week and change a decision. subject 1-3 words (<=80), text <=200 characters.
- {"type":"update_fact","id":"f.xxx","subject":"...","text":"..."} — refine or correct an existing fact from the context; id is required, subject/text may be partial.
- {"type":"thread_block","thread_id":"r.xxx","thread":"...","heading":"...","text":"...","subject":"..."} — a note, research, instruction or several related thoughts. If the topic already exists in the context, pass thread_id; otherwise pass thread (the new thread's name). heading is short (<=120; ending in "?" means an open question), text <=500, subject 1-3 words optional.
- {"type":"list_add","list":"films","title":"...","note":"..."} — only when asked to remember a list item. title <=120, note <=300.
- {"type":"none","reason":"..."} — save nothing: empty noise, an unchanged duplicate, or a secret.

Rules:
- Use only what is in the dump text and the context. Do not invent dates, numbers, names or links.
- Do not duplicate existing records. If the dump is already covered by a record and adds nothing new — none. If it refines a fact — update_fact with an id from the context.
- Take id and thread_id only from the context list; never invent an id.
- Do not specify a project: the server sets the project from the dump itself.
- Do not copy secrets, tokens, passwords or keys into records; if the dump consists of a secret — none.
- One fact-thought → fact. A note/document/several thoughts → thread_block. Several independent thoughts in one dump → several actions.
- Do not exceed the action limit given in the request. Write in the language of the dump. Return only JSON, no markdown or explanations.`

type Runner struct {
	st  *store.Store
	llm *Client
	log *slog.Logger
}

func NewRunner(st *store.Store, llm *Client, log *slog.Logger) *Runner {
	if log == nil {
		log = slog.Default()
	}
	return &Runner{st: st, llm: llm, log: log}
}

type Options struct {
	Limit  int
	DryRun bool
}

type Outcome struct {
	CaptureID int64    `json:"capture"`
	Actions   []string `json:"actions,omitempty"`
	Error     string   `json:"error,omitempty"`
	DryRun    bool     `json:"dry_run,omitempty"`
}

type Result struct {
	Processed int       `json:"processed"`
	Distilled int       `json:"distilled"`
	Applied   int       `json:"applied"`
	Failed    int       `json:"failed"`
	Tokens    int       `json:"tokens"`
	DryRun    bool      `json:"dry_run,omitempty"`
	Outcomes  []Outcome `json:"outcomes,omitempty"`
}

type action struct {
	Type     string `json:"type"`
	ID       string `json:"id,omitempty"`
	Subject  string `json:"subject,omitempty"`
	Text     string `json:"text,omitempty"`
	ThreadID string `json:"thread_id,omitempty"`
	Thread   string `json:"thread,omitempty"`
	Heading  string `json:"heading,omitempty"`
	List     string `json:"list,omitempty"`
	Title    string `json:"title,omitempty"`
	Note     string `json:"note,omitempty"`
	Reason   string `json:"reason,omitempty"`
}

type decision struct {
	Actions []action `json:"actions"`
}

type contextEntry struct {
	ID      string
	Type    string
	Slug    string
	Project string
	Heading string
	Text    string
}

// RunOnce distills one batch of captures. Model/transport errors stop the run
// so a failed provider does not burn through the whole inbox; a bad answer for
// one specific dump increments its attempts and moves on to the next.
func (r *Runner) RunOnce(ctx context.Context, opts Options) (Result, error) {
	limit := opts.Limit
	if limit < 1 || limit > 100 {
		limit = 20
	}
	captures, err := r.st.PendingCaptures(limit)
	if err != nil {
		return Result{}, err
	}
	res := Result{DryRun: opts.DryRun}
	for _, cap := range captures {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		out, tokens, err := r.process(ctx, cap, opts.DryRun)
		res.Processed++
		res.Tokens += tokens
		if err != nil {
			if isModelError(err) {
				if !opts.DryRun {
					_ = r.st.RecordGardenError(err.Error())
				}
				return res, err
			}
			res.Failed++
			out.Error = err.Error()
			res.Outcomes = append(res.Outcomes, out)
			r.log.Warn("garden capture failed", "capture", cap.ID, "err", err)
			if !opts.DryRun {
				_ = r.st.CaptureFailed(cap.ID, err.Error())
			}
			continue
		}
		if !opts.DryRun {
			res.Distilled++
			for _, a := range out.Actions {
				if a != "none" {
					res.Applied++
				}
			}
			if err := r.st.MarkCaptureDistilled(cap.ID, "gardener", map[string]any{
				"actions": out.Actions, "model": r.llm.Model(), "tokens": tokens,
			}); err != nil {
				return res, err
			}
		}
		res.Outcomes = append(res.Outcomes, out)
	}
	if !opts.DryRun && res.Processed > 0 {
		if err := r.st.RecordGardenRun(res.Processed, res.Distilled, res.Applied, res.Failed, res.Tokens, r.llm.Model()); err != nil {
			return res, err
		}
	}
	return res, nil
}

// modelError marks failures that belong to the provider, not to one dump.
type modelError struct{ err error }

func (e *modelError) Error() string { return e.err.Error() }
func (e *modelError) Unwrap() error { return e.err }
func isModelError(err error) bool {
	var me *modelError
	return errors.As(err, &me)
}

func (r *Runner) process(ctx context.Context, cap store.Capture, dryRun bool) (Outcome, int, error) {
	entries, err := r.contextFor(cap)
	if err != nil {
		return Outcome{CaptureID: cap.ID}, 0, err
	}
	limit := actionLimit(cap)
	user := buildUserPrompt(cap, entries, limit)
	content, usage, err := r.llm.Chat(ctx, systemPrompt, user)
	if err != nil {
		return Outcome{CaptureID: cap.ID}, 0, &modelError{err: err}
	}
	dec, err := parseDecision(content)
	if err != nil {
		return Outcome{CaptureID: cap.ID}, usage.TotalTokens, err
	}
	allowed := make(map[string]contextEntry, len(entries))
	for _, e := range entries {
		allowed[e.ID] = e
	}
	if len(dec.Actions) > limit {
		return Outcome{CaptureID: cap.ID}, usage.TotalTokens,
			fmt.Errorf("model returned %d actions, max %d", len(dec.Actions), limit)
	}
	for i, a := range dec.Actions {
		if err := validateAction(a, cap, allowed); err != nil {
			return Outcome{CaptureID: cap.ID}, usage.TotalTokens, fmt.Errorf("action %d: %w", i+1, err)
		}
	}
	out := Outcome{CaptureID: cap.ID, DryRun: dryRun}
	if dryRun {
		for _, a := range dec.Actions {
			out.Actions = append(out.Actions, describeAction(a))
		}
		if len(out.Actions) == 0 {
			out.Actions = []string{"none"}
		}
		return out, usage.TotalTokens, nil
	}
	for i, a := range dec.Actions {
		summary, err := r.applyAction(a, cap, allowed)
		if err != nil {
			return Outcome{CaptureID: cap.ID}, usage.TotalTokens, fmt.Errorf("action %d: %w", i+1, err)
		}
		out.Actions = append(out.Actions, summary)
	}
	if len(out.Actions) == 0 {
		out.Actions = []string{"none"}
	}
	return out, usage.TotalTokens, nil
}

func (r *Runner) contextFor(cap store.Capture) ([]contextEntry, error) {
	q := strings.TrimSpace(cap.Text)
	if utf8.RuneCountInString(q) > 1200 {
		q = string([]rune(q)[:1200])
	}
	recall, err := r.st.Recall(store.RecallQuery{
		Query: q, K: 8, Budget: 1600, SkipTouch: true, DefaultProject: cap.Project,
	})
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var out []contextEntry
	for _, h := range recall.Hits {
		if h.Type == "capture" || seen[h.RecordID] {
			continue
		}
		seen[h.RecordID] = true
		out = append(out, contextEntry{
			ID: h.RecordID, Type: h.Type, Slug: h.Slug, Project: h.Project,
			Heading: h.Heading, Text: h.Text,
		})
		if len(out) == 6 {
			break
		}
	}
	return out, nil
}

// actionLimit scales with dump size: 5 for short thoughts, up to 25 for the
// 8 KB ceiling. A long research dump needs one block per thought, not five.
func actionLimit(cap store.Capture) int {
	n := 5 + utf8.RuneCountInString(cap.Text)/600
	if n > maxActionsCap {
		n = maxActionsCap
	}
	return n
}

func buildUserPrompt(cap store.Capture, entries []contextEntry, limit int) string {
	var b strings.Builder
	project := cap.Project
	if project == "" {
		project = "~"
	}
	fmt.Fprintf(&b, "Dump project: %s\nDump #%d:\n%s\n\nSimilar existing records:\n", project, cap.ID, cap.Text)
	if len(entries) == 0 {
		b.WriteString("(none)\n")
	} else {
		for _, e := range entries {
			p := e.Project
			if p == "" {
				p = "~"
			}
			fmt.Fprintf(&b, "- id=%s type=%s project=%s slug=%s | %s: %s\n",
				e.ID, e.Type, p, e.Slug, clip(e.Heading, 120), clip(e.Text, 320))
		}
	}
	fmt.Fprintf(&b, "\nReturn JSON actions (at most %d).", limit)
	return b.String()
}

func parseDecision(content string) (decision, error) {
	s := strings.TrimSpace(content)
	start := strings.Index(s, "{")
	end := strings.LastIndex(s, "}")
	if start < 0 || end <= start {
		return decision{}, fmt.Errorf("model did not return a JSON object")
	}
	s = s[start : end+1]
	dec := json.NewDecoder(strings.NewReader(s))
	dec.DisallowUnknownFields()
	var out decision
	if err := dec.Decode(&out); err != nil {
		return decision{}, fmt.Errorf("bad model JSON: %w", err)
	}
	return out, nil
}

func validateAction(a action, cap store.Capture, allowed map[string]contextEntry) error {
	if a.Type != "none" {
		fields := []string{a.Subject, a.Text, a.Thread, a.Heading, a.List, a.Title, a.Note}
		if text.LooksSecret(strings.Join(fields, "\n")) {
			return fmt.Errorf("action looks like a secret")
		}
	}
	switch a.Type {
	case "none":
		return nil
	case "fact":
		return validateFactFields(a.Subject, a.Text)
	case "update_fact":
		if a.ID == "" {
			return fmt.Errorf("update_fact requires id")
		}
		e, ok := allowed[a.ID]
		if !ok || e.Type != "fact" {
			return fmt.Errorf("update_fact id %q is not a fact from context", a.ID)
		}
		if a.Subject == "" && a.Text == "" {
			return fmt.Errorf("update_fact requires subject or text")
		}
		if a.Subject != "" {
			if err := validateSubject(a.Subject); err != nil {
				return err
			}
		}
		if a.Text != "" {
			if err := validateText(a.Text, 200); err != nil {
				return fmt.Errorf("fact text: %w", err)
			}
		}
		return nil
	case "thread_block":
		if a.ThreadID == "" && strings.TrimSpace(a.Thread) == "" {
			return fmt.Errorf("thread_block requires thread_id or thread")
		}
		if a.ThreadID != "" {
			e, ok := allowed[a.ThreadID]
			if !ok || e.Type != "thread" {
				return fmt.Errorf("thread_id %q is not a thread from context", a.ThreadID)
			}
		}
		if utf8.RuneCountInString(strings.TrimSpace(a.Thread)) > 120 {
			return fmt.Errorf("thread name is too long (max 120)")
		}
		if utf8.RuneCountInString(a.Heading) > 120 {
			return fmt.Errorf("heading is too long (max 120)")
		}
		if err := validateText(a.Text, 500); err != nil {
			return fmt.Errorf("block text: %w", err)
		}
		if a.Subject != "" {
			if err := validateSubject(a.Subject); err != nil {
				return err
			}
		}
		return nil
	case "list_add":
		if strings.TrimSpace(a.List) == "" || strings.TrimSpace(a.Title) == "" {
			return fmt.Errorf("list_add requires list and title")
		}
		if utf8.RuneCountInString(strings.TrimSpace(a.List)) > 120 {
			return fmt.Errorf("list name is too long (max 120)")
		}
		if utf8.RuneCountInString(strings.TrimSpace(a.Title)) > 120 {
			return fmt.Errorf("list title is too long (max 120)")
		}
		if utf8.RuneCountInString(a.Note) > 300 {
			return fmt.Errorf("list note is too long (max 300)")
		}
		return nil
	default:
		return fmt.Errorf("unknown action type %q", a.Type)
	}
}

func validateFactFields(subject, body string) error {
	if err := validateSubject(subject); err != nil {
		return err
	}
	if err := validateText(body, 200); err != nil {
		return fmt.Errorf("fact text: %w", err)
	}
	if text.LooksSecret(subject + "\n" + body) {
		return fmt.Errorf("fact looks like a secret")
	}
	return nil
}

func validateSubject(subject string) error {
	subject = strings.TrimSpace(subject)
	if subject == "" {
		return fmt.Errorf("subject is required")
	}
	if words := strings.Fields(text.Normalize(subject)); len(words) == 0 || len(words) > 3 {
		return fmt.Errorf("subject must be 1-3 words")
	}
	if utf8.RuneCountInString(subject) > 80 {
		return fmt.Errorf("subject is too long (max 80)")
	}
	return nil
}

func validateText(body string, max int) error {
	body = strings.TrimSpace(body)
	if body == "" {
		return fmt.Errorf("text is required")
	}
	if utf8.RuneCountInString(body) > max {
		return fmt.Errorf("text is too long (max %d characters)", max)
	}
	return nil
}

func (r *Runner) applyAction(a action, cap store.Capture, allowed map[string]contextEntry) (string, error) {
	switch a.Type {
	case "none":
		return "none", nil
	case "fact":
		res, err := r.st.RememberFact(strings.TrimSpace(a.Subject), strings.TrimSpace(a.Text), cap.Project, 0, "gardener")
		if err != nil {
			return "", err
		}
		return "fact " + res.Record.ID, nil
	case "update_fact":
		rec, err := r.st.GetRecord(a.ID)
		if err != nil {
			return "", err
		}
		if rec.Type != "fact" || rec.Status == "dead" {
			return "", fmt.Errorf("record %s is not a live fact", a.ID)
		}
		patch := map[string]string{}
		if s := strings.TrimSpace(a.Subject); s != "" {
			patch["subject"] = s
		}
		if s := strings.TrimSpace(a.Text); s != "" {
			patch["text"] = s
		}
		raw, _ := json.Marshal(patch)
		reason := fmt.Sprintf("gardener: capture #%d", cap.ID)
		updated, err := r.st.Revise(rec.ID, rec.Rev, raw, reason, "gardener")
		if err != nil {
			return "", err
		}
		return "update_fact " + updated.ID, nil
	case "thread_block":
		name := strings.TrimSpace(a.Thread)
		if a.ThreadID != "" {
			rec, err := r.st.GetRecord(a.ThreadID)
			if err != nil {
				return "", err
			}
			if rec.Type != "thread" || rec.Status == "dead" {
				return "", fmt.Errorf("record %s is not a live thread", a.ThreadID)
			}
			name = rec.Title
		}
		res, err := r.st.ThreadAppend(name, strings.TrimSpace(a.Heading), strings.TrimSpace(a.Text),
			cap.Project, strings.TrimSpace(a.Subject), "gardener")
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("thread %s#%d", res.Record.Slug, res.Block.Ord), nil
	case "list_add":
		item, _, err := r.st.ListAdd(strings.TrimSpace(a.List), strings.TrimSpace(a.Title),
			"want", 0, strings.TrimSpace(a.Note), cap.Project, nil, "gardener")
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("list %s/%s", a.List, item.ID), nil
	default:
		return "", fmt.Errorf("unknown action type %q", a.Type)
	}
}

func describeAction(a action) string {
	switch a.Type {
	case "fact":
		return "fact: " + clip(a.Subject, 80)
	case "update_fact":
		return "update_fact " + a.ID
	case "thread_block":
		if a.ThreadID != "" {
			return "thread_block " + a.ThreadID + ": " + clip(a.Heading, 80)
		}
		return "thread_block " + clip(a.Thread, 80) + ": " + clip(a.Heading, 80)
	case "list_add":
		return "list_add " + a.List + ": " + clip(a.Title, 80)
	case "none":
		return "none"
	default:
		return a.Type
	}
}

func clip(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n-1]) + "…"
}
