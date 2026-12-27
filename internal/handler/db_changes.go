package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/goydb/goydb/pkg/model"
	"github.com/goydb/goydb/pkg/port"
)

type DBChanges struct {
	Base
}

// FIXME: make config
const maxTimeout = time.Second * 60
const maxHeartbeat = time.Minute * 5

// changesStreamBatch is the number of changes the streaming feeds read at once.
const changesStreamBatch = 1000

func (s *DBChanges) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	defer r.Body.Close() //nolint:errcheck

	db := Database{Base: s.Base}.Do(w, r)
	if db == nil {
		return
	}

	session, ok := Authenticator{Base: s.Base}.DB(w, r, db)
	if !ok {
		return
	}

	query := r.URL.Query()
	includeDocs := boolOption("include_docs", false, query)
	options := model.ChangesOptions{
		Since:      strings.ReplaceAll(query.Get("since"), `"`, ""),
		Limit:      int(intOption("limit", 1000, query)),
		Timeout:    durationOption("timeout", time.Millisecond, maxTimeout, query),
		Heartbeat:  durationOption("heartbeat", time.Millisecond, maxHeartbeat, query),
		Filter:     query.Get("filter"),
		View:       query.Get("view"),
		Descending: boolOption("descending", false, query),
		Style:      query.Get("style"),
	}
	// seq_interval, conflicts, attachments, att_encoding_info are accepted
	// for CouchDB API compatibility.

	if r.Method == "POST" {
		var body struct {
			DocIDs   []string               `json:"doc_ids"`
			Selector map[string]interface{} `json:"selector"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err == nil {
			options.DocIDs = body.DocIDs
			options.Selector = body.Selector
		}
	}

	if ref := designFunctionRef(&options); ref != "" {
		ddoc, err := db.GetDocument(r.Context(), "_design/"+strings.SplitN(ref, "/", 2)[0])
		if err != nil {
			WriteError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if ddoc == nil || ddoc.Deleted {
			WriteError(w, http.StatusNotFound, "missing design document of filter "+ref)
			return
		}
	}

	feed := query.Get("feed")
	if feed == "" {
		feed = "normal"
	}
	options.Feed = feed

	// Route to appropriate handler based on feed type
	switch feed {
	case "normal", "longpoll":
		s.handleNormalFeed(w, r, db, &options, includeDocs, session)
	case "continuous":
		s.handleContinuousFeed(w, r, db, &options, includeDocs, session)
	case "eventsource":
		s.handleEventSourceFeed(w, r, db, &options, includeDocs, session)
	default:
		WriteError(w, http.StatusBadRequest, "invalid feed type")
	}
}

// filteredChanges returns up to options.Limit changes that pass the filters, the
// sequence to resume from and the number of remaining changes. As in CouchDB the
// limit applies to the filtered changes, and the sequence covers the changes
// that were filtered out so that clients make progress.
func (s *DBChanges) filteredChanges(ctx context.Context, db port.Database, options model.ChangesOptions, r *http.Request, session *model.Session) ([]*model.Document, uint64, int, error) {
	filtered := options.Filter != "" || len(options.DocIDs) > 0
	limit := options.Limit
	if options.Descending && filtered {
		options.Limit = math.MaxInt // since can't be used to get the next batch
	} else if limit > 0 && filtered {
		options.Limit = max(limit, changesStreamBatch)
	}

	var result []*model.Document
	var lastSeq uint64
	for {
		// options.Since is resolved by db.Changes in case of since=now
		changes, pending, err := db.Changes(ctx, &options)
		if err != nil {
			return nil, 0, 0, err
		}
		if since, _ := strconv.ParseUint(options.Since, 10, 64); since > lastSeq {
			lastSeq = since
		}
		seqs := make([]uint64, len(changes))
		for i, doc := range changes {
			seqs[i] = doc.LocalSeq
			lastSeq = max(lastSeq, doc.LocalSeq)
		}

		result = append(result, s.applyFilters(ctx, db, changes, &options, r, session)...)
		if limit > 0 && len(result) > limit {
			result = result[:limit]
			if !options.Descending {
				lastSeq = result[limit-1].LocalSeq
				for _, seq := range seqs {
					if seq > lastSeq {
						pending++
					}
				}
			}
		}
		if !filtered || options.Descending || limit <= 0 || len(result) >= limit || pending == 0 || len(changes) == 0 {
			return result, lastSeq, pending, nil
		}
		options.Since = strconv.FormatUint(lastSeq, 10)
	}
}

func (s *DBChanges) handleNormalFeed(w http.ResponseWriter, r *http.Request, db port.Database, options *model.ChangesOptions, includeDocs bool, session *model.Session) {
	type result struct {
		changes []*model.Document
		lastSeq uint64
		pending int
		err     error
	}
	done := make(chan result, 1)
	go func() {
		var res result
		res.changes, res.lastSeq, res.pending, res.err = s.filteredChanges(r.Context(), db, *options, r, session)
		done <- res
	}()

	w.Header().Set("Content-Type", "application/json")

	// Keep the connection alive while waiting for changes.
	var heartbeat <-chan time.Time
	if options.Heartbeat > 0 {
		ticker := time.NewTicker(options.Heartbeat)
		defer ticker.Stop()
		heartbeat = ticker.C
	}
	var res result
	started := false
wait:
	for {
		select {
		case res = <-done:
			break wait
		case <-heartbeat:
			started = true
			_, _ = fmt.Fprint(w, "\n")
			_ = http.NewResponseController(w).Flush()
		}
	}

	if res.err != nil {
		if r.Context().Err() != nil {
			return // client is gone
		}
		if started {
			s.Logger.Warnf(r.Context(), "failed to read changes", "error", res.err)
			panic(http.ErrAbortHandler) // status is already sent, abort the response
		}
		WriteError(w, http.StatusInternalServerError, res.err.Error())
		return
	}

	_, _ = fmt.Fprintln(w, `{"results":[`)

	// print an empty line like couchdb
	if options.Limit == 0 {
		_, _ = fmt.Fprintln(w, "")
	}

	for i, doc := range res.changes {
		err := json.NewEncoder(w).Encode(s.changeDoc(r.Context(), db, doc, options, includeDocs))
		if err != nil {
			s.Logger.Warnf(r.Context(), "failed to encode change", "error", err)
			break
		}
		if i < len(res.changes)-1 {
			_, _ = fmt.Fprint(w, `,`)
		}
	}

	_, _ = fmt.Fprintln(w, `],`)
	_, _ = fmt.Fprintf(w, `"last_seq":"%d","pending":%d}`, res.lastSeq, res.pending)
}

func (s *DBChanges) handleContinuousFeed(w http.ResponseWriter, r *http.Request, db port.Database, options *model.ChangesOptions, includeDocs bool, session *model.Session) {
	w.Header().Set("Content-Type", "application/json")
	s.streamChanges(w, r, db, options, session, "\n", func(doc *model.Document) error {
		return json.NewEncoder(w).Encode(s.changeDoc(r.Context(), db, doc, options, includeDocs))
	})
}

func (s *DBChanges) handleEventSourceFeed(w http.ResponseWriter, r *http.Request, db port.Database, options *model.ChangesOptions, includeDocs bool, session *model.Session) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	s.streamChanges(w, r, db, options, session, ": heartbeat\n\n", func(doc *model.Document) error {
		data, err := json.Marshal(s.changeDoc(r.Context(), db, doc, options, includeDocs))
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(w, "data: %s\n\n", data)
		return err
	})
}

// streamChanges writes all changes since options.Since and then every new one
// until the client disconnects, the limit is reached or nothing happened for
// options.Timeout.
//
// Change notifications only serve as wake-up, the changes themselves are always
// read from the changes index. So none is lost if the client is slow.
func (s *DBChanges) streamChanges(w http.ResponseWriter, r *http.Request, db port.Database, options *model.ChangesOptions, session *model.Session, heartbeatMsg string, write func(doc *model.Document) error) {
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	rc := http.NewResponseController(w)

	// Subscribe before reading to not miss changes in between.
	changed := make(chan struct{}, 1)
	err := db.AddListener(ctx, port.ChangeListenerFunc(func(ctx context.Context, _ *model.Document) error {
		select {
		case changed <- struct{}{}:
		default:
		}
		return ctx.Err()
	}))
	if err != nil {
		WriteError(w, http.StatusInternalServerError, err.Error())
		return
	}

	since := options.Since
	if options.SinceNow() {
		latest, _, err := db.Changes(ctx, &model.ChangesOptions{Descending: true, Limit: 1})
		if err != nil {
			WriteError(w, http.StatusInternalServerError, err.Error())
			return
		}
		since = "0"
		if len(latest) > 0 {
			since = strconv.FormatUint(latest[0].LocalSeq, 10)
		}
	}

	var heartbeat, timeout <-chan time.Time
	var timeoutTimer *time.Timer
	if options.Heartbeat > 0 {
		ticker := time.NewTicker(options.Heartbeat)
		defer ticker.Stop()
		heartbeat = ticker.C
	} else if options.Timeout > 0 {
		timeoutTimer = time.NewTimer(options.Timeout)
		defer timeoutTimer.Stop()
		timeout = timeoutTimer.C
	}

	remaining := -1 // unlimited, unless requested
	if r.URL.Query().Get("limit") != "" {
		remaining = max(options.Limit, 1) // like CouchDB, 0 is the same as 1
	}

	if err := rc.Flush(); err != nil { // send headers
		WriteError(w, http.StatusInternalServerError, "streaming not supported")
		return
	}

	for {
		// Write everything that is available.
		for {
			changes, pending, err := db.Changes(ctx, &model.ChangesOptions{Since: since, Limit: changesStreamBatch})
			if err != nil {
				if ctx.Err() == nil {
					s.Logger.Warnf(ctx, "failed to read changes", "error", err)
				}
				return
			}
			if len(changes) == 0 {
				break
			}
			since = strconv.FormatUint(changes[len(changes)-1].LocalSeq, 10)

			changes = s.applyFilters(ctx, db, changes, options, r, session)
			for _, doc := range changes {
				if err := write(doc); err != nil {
					s.Logger.Warnf(ctx, "failed to write change", "error", err)
					return
				}
				if remaining--; remaining == 0 {
					_ = rc.Flush()
					return
				}
			}
			if len(changes) > 0 {
				if err := rc.Flush(); err != nil {
					return
				}
				if timeoutTimer != nil {
					timeoutTimer.Reset(options.Timeout)
				}
			}
			if pending == 0 {
				break
			}
		}

		// Wait for more.
	wait:
		for {
			select {
			case <-ctx.Done():
				return
			case <-timeout:
				return
			case <-changed:
				break wait
			case <-heartbeat:
				if _, err := fmt.Fprint(w, heartbeatMsg); err != nil {
					return
				}
				if err := rc.Flush(); err != nil {
					return
				}
			}
		}
	}
}

// changeDoc builds the response row of a change.
func (s *DBChanges) changeDoc(ctx context.Context, db port.Database, doc *model.Document, options *model.ChangesOptions, includeDocs bool) *ChangeDoc {
	cd := &ChangeDoc{
		Seq:     strconv.FormatUint(doc.LocalSeq, 10),
		ID:      doc.ID,
		Deleted: doc.Deleted,
		Changes: []Revisions{{Rev: doc.Rev}},
	}
	if options.Style == "all_docs" {
		if leaves, err := db.GetLeaves(ctx, doc.ID); err == nil && len(leaves) > 0 {
			cd.Changes = make([]Revisions, len(leaves))
			for li, l := range leaves {
				cd.Changes[li] = Revisions{Rev: l.Rev}
			}
		}
	}
	if includeDocs {
		cd.Doc = doc.Data
	}
	return cd
}

// applyFilters applies all configured filters to a slice of documents
func (s *DBChanges) applyFilters(ctx context.Context, db port.Database, changes []*model.Document, options *model.ChangesOptions, r *http.Request, session *model.Session) []*model.Document {
	// Apply doc_ids filter when present
	if len(options.DocIDs) > 0 {
		changes = s.filterByDocIDs(changes, options.DocIDs)
	}

	switch {
	case options.Filter == "_selector" && options.Selector != nil:
		changes = s.filterBySelector(ctx, changes, options.Selector)
	case options.Filter == "_design":
		changes = s.filterByDesign(changes)
	case options.Filter == "_view" && options.View != "":
		changes = s.filterByView(ctx, db, changes, options.View)
	case options.Filter != "" && options.Filter != "_doc_ids" && options.Filter != "_selector":
		changes = s.filterByCustomFilter(ctx, db, changes, options.Filter, r, session)
	}

	return changes
}

// designFunctionRef returns the "ddoc/function" that is used as filter, if any.
func designFunctionRef(options *model.ChangesOptions) string {
	switch options.Filter {
	case "", "_doc_ids", "_selector", "_design":
		return ""
	case "_view":
		return strings.TrimPrefix(options.View, "_design/")
	default:
		return strings.TrimPrefix(options.Filter, "_design/")
	}
}

func (s *DBChanges) filterByDesign(changes []*model.Document) []*model.Document {
	filtered := make([]*model.Document, 0)
	for _, doc := range changes {
		if strings.HasPrefix(doc.ID, "_design/") {
			filtered = append(filtered, doc)
		}
	}
	return filtered
}

func (s *DBChanges) filterByDocIDs(changes []*model.Document, docIDs []string) []*model.Document {
	allowed := make(map[string]bool, len(docIDs))
	for _, id := range docIDs {
		allowed[id] = true
	}
	filtered := changes[:0]
	for _, doc := range changes {
		if allowed[doc.ID] {
			filtered = append(filtered, doc)
		}
	}
	return filtered
}

func (s *DBChanges) filterBySelector(ctx context.Context, changes []*model.Document, selectorMap map[string]interface{}) []*model.Document {
	// Parse selector using existing FindQuery infrastructure
	fq := model.FindQuery{}
	selectorJSON, _ := json.Marshal(map[string]interface{}{"selector": selectorMap})
	if err := json.Unmarshal(selectorJSON, &fq); err != nil {
		s.Logger.Warnf(ctx, "invalid selector", "error", err)
		return changes
	}

	// Filter documents using SelectorQuery.Match()
	filtered := make([]*model.Document, 0, len(changes))
	for _, doc := range changes {
		if matches, err := fq.Selector.Match(doc); err == nil && matches {
			filtered = append(filtered, doc)
		}
	}

	return filtered
}

func (s *DBChanges) filterByView(ctx context.Context, db port.Database, changes []*model.Document, viewPath string) []*model.Document {
	// Parse view path: accepts both "ddoc/viewname" and "_design/ddoc/viewname"
	path := strings.TrimPrefix(viewPath, "_design/")
	parts := strings.SplitN(path, "/", 2)
	if len(parts) < 2 {
		s.Logger.Warnf(ctx, "invalid view path", "path", viewPath)
		return changes
	}
	designDocID := "_design/" + parts[0]
	viewName := parts[1]

	// Load design doc
	ddoc, err := db.GetDocument(ctx, designDocID)
	if err != nil || ddoc == nil {
		s.Logger.Warnf(ctx, "design doc not found", "id", designDocID)
		return changes
	}

	// Get view definition
	view, ok := ddoc.View(viewName)
	if !ok {
		s.Logger.Warnf(ctx, "view not found", "name", viewName)
		return changes
	}

	// Get view server builder
	builder := db.ViewEngine(ddoc.Language())
	if builder == nil {
		s.Logger.Warnf(ctx, "view engine not found", "language", ddoc.Language())
		return changes
	}

	viewServer, err := builder(view.MapFn)
	if err != nil {
		s.Logger.Warnf(ctx, "failed to compile view", "error", err)
		return changes
	}

	// Execute view for each document and include if it emits
	filtered := make([]*model.Document, 0, len(changes))
	for _, doc := range changes {
		results, err := viewServer.ExecuteView(ctx, []*model.Document{doc})
		if err == nil && len(results) > 0 {
			// Document emitted something, include it
			filtered = append(filtered, doc)
		}
	}

	return filtered
}

func (s *DBChanges) filterByCustomFilter(ctx context.Context, db port.Database, changes []*model.Document, filterPath string, r *http.Request, session *model.Session) []*model.Document {
	// Parse filter path: accepts both "ddoc/filtername" and "_design/ddoc/filtername"
	path := strings.TrimPrefix(filterPath, "_design/")
	parts := strings.SplitN(path, "/", 2)
	if len(parts) < 2 {
		s.Logger.Warnf(ctx, "invalid filter path", "path", filterPath)
		return changes
	}
	designDocID := "_design/" + parts[0]
	filterName := parts[1]

	// Load design doc
	ddoc, err := db.GetDocument(ctx, designDocID)
	if err != nil || ddoc == nil {
		s.Logger.Warnf(ctx, "design doc not found", "id", designDocID)
		return changes
	}

	// Get filter function
	filter, ok := ddoc.Filter(filterName)
	if !ok {
		s.Logger.Warnf(ctx, "filter not found", "name", filterName)
		return changes
	}

	// Get filter server builder
	builder := db.FilterEngine(ddoc.Language())
	if builder == nil {
		s.Logger.Warnf(ctx, "filter engine not found", "language", ddoc.Language())
		return changes
	}

	// Compile filter
	filterServer, err := builder(filter.FilterFn)
	if err != nil {
		s.Logger.Warnf(ctx, "failed to compile filter", "error", err)
		return changes
	}

	// Prepare request context with session info
	sessionForCtx := session
	if sessionForCtx == nil {
		sessionForCtx = &model.Session{}
	}
	req := map[string]interface{}{
		"query":   make(map[string]interface{}),
		"userCtx": userCtxToJS(sessionForCtx, db.Name()),
	}

	// Add all query parameters to req.query
	for key, values := range r.URL.Query() {
		if len(values) > 0 {
			req["query"].(map[string]interface{})[key] = values[0]
		}
	}

	// Execute filter for each document
	filtered := make([]*model.Document, 0, len(changes))
	for _, doc := range changes {
		passed, err := filterServer.ExecuteFilter(ctx, doc, req)
		if err != nil {
			s.Logger.Warnf(ctx, "filter execution error", "error", err)
			continue
		}
		if passed {
			filtered = append(filtered, doc)
		}
	}

	return filtered
}

type ChangeDoc struct {
	Seq     string                 `json:"seq"`
	ID      string                 `json:"id"`
	Changes []Revisions            `json:"changes"`
	Deleted bool                   `json:"deleted,omitempty"`
	Doc     map[string]interface{} `json:"doc,omitempty"`
}

type Revisions struct {
	Rev string `json:"rev"`
}
