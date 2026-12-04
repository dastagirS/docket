package docket

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"io/fs"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

//go:embed web/*
var assets embed.FS

const (
	requestBytesMax       = 65536
	requestsConcurrentMax = 32
	requestsPerMinuteMax  = 600
)

type Server struct {
	store     *Store
	origin    *url.URL
	slots     chan struct{}
	rateMutex sync.Mutex
	window    time.Time
	requests  int
}

func NewServer(store *Store, publicURL string) (http.Handler, error) {
	origin, err := url.Parse(publicURL)
	if err != nil || origin == nil || (origin.Scheme != "http" && origin.Scheme != "https") || origin.Host == "" || origin.User != nil || (origin.Path != "" && origin.Path != "/") || origin.RawQuery != "" || origin.Fragment != "" {
		return nil, errors.New("public URL must be an http(s) origin without credentials, path, query, or fragment")
	}
	server := &Server{store: store, origin: origin, slots: make(chan struct{}, requestsConcurrentMax), window: time.Now()}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/projects", server.projects)
	mux.HandleFunc("POST /api/projects", server.createProject)
	mux.HandleFunc("GET /api/projects/{project}", server.project)
	mux.HandleFunc("GET /api/projects/{project}/stats", server.projectStats)
	mux.HandleFunc("GET /api/projects/{project}/epics", server.epics)
	mux.HandleFunc("POST /api/projects/{project}/epics", server.createEpic)
	mux.HandleFunc("PATCH /api/projects/{project}/epics/{epic}", server.updateEpic)
	mux.HandleFunc("PATCH /api/projects/{project}", server.updateProject)
	mux.HandleFunc("GET /api/projects/{project}/tickets", server.tickets)
	mux.HandleFunc("POST /api/projects/{project}/tickets", server.createTicket)
	mux.HandleFunc("GET /api/projects/{project}/tickets/{ticket}", server.ticket)
	mux.HandleFunc("PATCH /api/projects/{project}/tickets/{ticket}", server.updateTicket)
	mux.HandleFunc("PATCH /api/projects/{project}/tickets/{ticket}/owner", server.updateTicketOwner)
	mux.HandleFunc("GET /api/projects/{project}/tickets/{ticket}/comments", server.comments)
	mux.HandleFunc("POST /api/projects/{project}/tickets/{ticket}/comments", server.createComment)
	mux.HandleFunc("GET /api/projects/{project}/tickets/{ticket}/attachments", server.attachments)
	mux.HandleFunc("POST /api/projects/{project}/tickets/{ticket}/attachments", server.createAttachment)
	mux.HandleFunc("GET /api/projects/{project}/tickets/{ticket}/attachments/{attachment}", server.attachment)
	mux.HandleFunc("DELETE /api/projects/{project}/tickets/{ticket}/attachments/{attachment}", server.deleteAttachment)
	mux.HandleFunc("GET /api/projects/{project}/tickets/{ticket}/history", server.events)
	mux.HandleFunc("GET /api/projects/{project}/events", server.events)
	mux.HandleFunc("GET /healthz", server.health)
	files, err := fs.Sub(assets, "web")
	if err != nil {
		return nil, err
	}
	mux.Handle("GET /assets/", http.StripPrefix("/assets/", http.FileServerFS(files)))
	mux.HandleFunc("GET /", func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path != "/" && !validProjectPath(request.URL.Path) {
			http.NotFound(writer, request)
			return
		}
		page, err := assets.ReadFile("web/index.html")
		if err != nil {
			server.fail(writer, err)
			return
		}
		writer.Header().Set("Content-Type", "text/html; charset=utf-8")
		if _, err := writer.Write(page); err != nil {
			slog.Warn("page response interrupted")
		}
	})
	return server.protect(mux), nil
}

func validProjectPath(path string) bool {
	parts := strings.Split(strings.TrimPrefix(path, "/"), "/")
	if len(parts) != 2 || parts[0] != "projects" {
		return false
	}
	id, err := strconv.ParseInt(parts[1], 10, 64)
	return err == nil && id > 0
}

func (server *Server) protect(next http.Handler) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self'; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		writer.Header().Set("X-Content-Type-Options", "nosniff")
		writer.Header().Set("Referrer-Policy", "no-referrer")
		writer.Header().Set("Cache-Control", "no-store")
		// Host validation also blocks DNS rebinding. Proxy headers are deliberately not trusted.
		if !strings.EqualFold(request.Host, server.origin.Host) {
			server.fail(writer, &problem{403, "Host does not match configured public URL"})
			return
		}
		if origin := request.Header.Get("Origin"); origin != "" && origin != server.origin.Scheme+"://"+server.origin.Host {
			server.fail(writer, &problem{403, "Cross-origin requests are not allowed"})
			return
		}
		if request.Header.Get("Sec-Fetch-Site") == "cross-site" {
			server.fail(writer, &problem{403, "Cross-site requests are not allowed"})
			return
		}
		server.rateMutex.Lock()
		if time.Since(server.window) >= time.Minute {
			server.window = time.Now()
			server.requests = 0
		}
		if server.requests <= requestsPerMinuteMax {
			server.requests++
		}
		allowed := server.requests <= requestsPerMinuteMax
		server.rateMutex.Unlock()
		if !allowed {
			writer.Header().Set("Retry-After", "60")
			server.fail(writer, &problem{429, "Request limit reached"})
			return
		}
		select {
		case server.slots <- struct{}{}:
			defer func() { <-server.slots }()
		default:
			server.fail(writer, &problem{503, "Server busy; try again later"})
			return
		}
		ctx, cancel := context.WithTimeout(request.Context(), queryTimeout)
		defer cancel()
		next.ServeHTTP(writer, request.WithContext(ctx))
	})
}

func (server *Server) fail(writer http.ResponseWriter, err error) {
	err = databaseProblem(err)
	failure := &problem{500, "Operation failed. Reload to check the result before trying again."}
	var known *problem
	if errors.As(err, &known) {
		failure = known
	} else if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		failure = &problem{503, "Request interrupted or database timed out; reload to check the result"}
	} else {
		slog.Error("request operation failed", "type", "internal")
	}
	server.send(writer, failure.status, map[string]string{"error": failure.message})
}

func (server *Server) send(writer http.ResponseWriter, status int, value any) {
	body, err := json.Marshal(value)
	if err != nil {
		http.Error(writer, "Response encoding failed", 500)
		return
	}
	writer.Header().Set("Content-Type", "application/json; charset=utf-8")
	writer.WriteHeader(status)
	if _, err := writer.Write(append(body, '\n')); err != nil {
		slog.Warn("JSON response interrupted")
	}
}

func decode(writer http.ResponseWriter, request *http.Request, value any) error {
	mediaType, _, err := mime.ParseMediaType(request.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		return &problem{415, "Content-Type must be application/json"}
	}
	request.Body = http.MaxBytesReader(writer, request.Body, requestBytesMax)
	body, err := io.ReadAll(request.Body)
	if err != nil || !utf8.Valid(body) {
		return &problem{400, "Request must be valid UTF-8 JSON within 64 KiB"}
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(value); err != nil {
		return &problem{400, "Invalid or oversized JSON request"}
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		return &problem{400, "Provide one JSON object"}
	}
	return nil
}

func identifiers(request *http.Request) (int64, int64, error) {
	project, err := strconv.ParseInt(request.PathValue("project"), 10, 64)
	if err != nil || project <= 0 {
		return 0, 0, &problem{400, "Invalid project ID"}
	}
	var ticket int64
	if value := request.PathValue("ticket"); value != "" {
		ticket, err = strconv.ParseInt(value, 10, 64)
		if err != nil || ticket <= 0 {
			return 0, 0, &problem{400, "Invalid ticket ID"}
		}
	}
	return project, ticket, nil
}

func page(request *http.Request) (int64, int, error) {
	after := int64(0)
	limit := PageSizeMax
	var err error
	if value := request.URL.Query().Get("after"); value != "" {
		after, err = strconv.ParseInt(value, 10, 64)
		if err != nil || after < 0 {
			return 0, 0, &problem{400, "Invalid after cursor"}
		}
	}
	if value := request.URL.Query().Get("limit"); value != "" {
		limit, err = strconv.Atoi(value)
		if err != nil || limit < 1 || limit > PageSizeMax {
			return 0, 0, &problem{400, "Limit must be between 1 and 100"}
		}
	}
	return after, limit, nil
}

func actor(request *http.Request) (string, error) {
	value := strings.TrimSpace(request.Header.Get("X-Docket-Actor"))
	if value == "" {
		value = "Owner"
	}
	if !validText(value, ActorBytesMax, true) {
		return "", &problem{400, "Invalid actor label"}
	}
	return value, nil
}

// session returns the caller-supplied session label used for ticket ownership. It is
// coordination, not authentication: anyone who can reach the server can send any value,
// exactly like X-Docket-Actor. An absent label means an unscoped caller.
func session(request *http.Request) (string, error) {
	value := strings.TrimSpace(request.Header.Get("X-Docket-Session"))
	if value == "" {
		return "", nil
	}
	if !validSession(value) {
		return "", &problem{400, "Session label must be 1-100 bytes and contain no control characters"}
	}
	return value, nil
}

func validSession(value string) bool {
	if !validText(value, SessionBytesMax, true) {
		return false
	}
	for _, character := range value {
		if unicode.IsControl(character) {
			return false
		}
	}
	return true
}

// Scoped tickets name their owner in the refusal so the caller knows who to ask.
func ownerLocked(ticket Ticket) error {
	owner := ticket.OwnerSession
	if owner == "" {
		owner = "another session"
	}
	return &problem{409, fmt.Sprintf("Ticket is scoped to %s; change its owner from the web UI", owner)}
}

func expectedVersion(request *http.Request) (int64, error) {
	value := request.Header.Get("If-Match")
	if value == "" {
		return 0, &problem{428, "If-Match with the current quoted version is required"}
	}
	if len(value) < 3 || value[0] != '"' || value[len(value)-1] != '"' {
		return 0, &problem{400, "If-Match must be a quoted positive version"}
	}
	version, err := strconv.ParseInt(value[1:len(value)-1], 10, 64)
	if err != nil || version <= 0 {
		return 0, &problem{400, "Invalid version"}
	}
	return version, nil
}

func (server *Server) health(writer http.ResponseWriter, request *http.Request) {
	if err := server.store.database.PingContext(request.Context()); err != nil {
		server.fail(writer, err)
		return
	}
	server.send(writer, 200, map[string]string{"status": "ok"})
}

func (server *Server) projects(writer http.ResponseWriter, request *http.Request) {
	after, limit, err := page(request)
	if err != nil {
		server.fail(writer, err)
		return
	}
	rows, err := server.store.database.QueryContext(request.Context(), "SELECT "+projectColumns+" FROM projects WHERE id>? ORDER BY id LIMIT ?", after, limit)
	if err != nil {
		server.fail(writer, err)
		return
	}
	defer rows.Close()
	items := []Project{}
	for rows.Next() {
		project, err := readProject(rows)
		if err != nil {
			server.fail(writer, err)
			return
		}
		items = append(items, project)
		after = project.ID
	}
	if err := rows.Err(); err != nil {
		server.fail(writer, err)
		return
	}
	server.send(writer, 200, map[string]any{"items": items, "next_cursor": after})
}

func (server *Server) project(writer http.ResponseWriter, request *http.Request) {
	projectID, _, err := identifiers(request)
	if err != nil {
		server.fail(writer, err)
		return
	}
	project, err := readProject(server.store.database.QueryRowContext(request.Context(), "SELECT "+projectColumns+" FROM projects WHERE id=?", projectID))
	if err != nil {
		server.fail(writer, err)
		return
	}
	writer.Header().Set("ETag", strconv.Quote(strconv.FormatInt(project.Version, 10)))
	server.send(writer, 200, project)
}

func (server *Server) projectStats(writer http.ResponseWriter, request *http.Request) {
	projectID, _, err := identifiers(request)
	if err != nil {
		server.fail(writer, err)
		return
	}
	if _, err := readProject(server.store.database.QueryRowContext(request.Context(), "SELECT "+projectColumns+" FROM projects WHERE id=?", projectID)); err != nil {
		server.fail(writer, err)
		return
	}
	var counts struct {
		Total    int64 `json:"total"`
		Active   int64 `json:"active"`
		Archived int64 `json:"archived"`
	}
	if err := server.store.database.QueryRowContext(request.Context(), "SELECT COUNT(*),COALESCE(SUM(archived=0),0),COALESCE(SUM(archived=1),0) FROM tickets WHERE project_id=?", projectID).Scan(&counts.Total, &counts.Active, &counts.Archived); err != nil {
		server.fail(writer, err)
		return
	}
	server.send(writer, http.StatusOK, counts)
}

func (server *Server) createProject(writer http.ResponseWriter, request *http.Request) {
	var input struct {
		Name     string   `json:"name"`
		Key      string   `json:"key"`
		Statuses []string `json:"statuses"`
		Labels   []string `json:"labels"`
	}
	if err := decode(writer, request, &input); err != nil {
		server.fail(writer, err)
		return
	}
	input.Name = strings.TrimSpace(input.Name)
	input.Key = strings.ToUpper(strings.TrimSpace(input.Key))
	validKey := len(input.Key) >= 2 && len(input.Key) <= 10
	for _, character := range input.Key {
		if !(character >= 'A' && character <= 'Z') && !(character >= '0' && character <= '9') {
			validKey = false
		}
	}
	if !validKey || !validText(input.Name, NameBytesMax, true) {
		server.fail(writer, &problem{400, "Name required (100 bytes max); key must be 2–10 letters/digits"})
		return
	}
	if input.Statuses == nil {
		input.Statuses = defaultStatuses
	}
	if err := validateStatuses(input.Statuses); err != nil {
		server.fail(writer, err)
		return
	}
	projectLabels, err := validateProjectLabels(input.Labels)
	if err != nil {
		server.fail(writer, err)
		return
	}
	label, err := actor(request)
	if err != nil {
		server.fail(writer, err)
		return
	}
	value, err := server.store.mutate(request.Context(), 0, nil, "project.created", label, func(transaction *sql.Tx) (any, error) {
		var count int
		if err := transaction.QueryRowContext(request.Context(), "SELECT COUNT(*) FROM projects").Scan(&count); err != nil {
			return nil, err
		}
		if count >= ProjectsMax {
			return nil, capacity
		}
		statuses, err := json.Marshal(input.Statuses)
		if err != nil {
			return nil, err
		}
		labels, err := json.Marshal(projectLabels)
		if err != nil {
			return nil, err
		}
		createdAt := time.Now().UTC().Format(time.RFC3339Nano)
		result, err := transaction.ExecContext(request.Context(), "INSERT INTO projects(name,key,statuses,labels,created_at) VALUES(?,?,?,?,?)", input.Name, input.Key, string(statuses), string(labels), createdAt)
		if err != nil {
			return nil, err
		}
		id, err := result.LastInsertId()
		return Project{ID: id, Name: input.Name, Key: input.Key, Statuses: input.Statuses, Labels: projectLabels, Version: 1, CreatedAt: createdAt}, err
	})
	if err != nil {
		server.fail(writer, err)
		return
	}
	server.send(writer, 201, value)
}

func (server *Server) updateProject(writer http.ResponseWriter, request *http.Request) {
	projectID, _, err := identifiers(request)
	if err != nil {
		server.fail(writer, err)
		return
	}
	version, err := expectedVersion(request)
	if err != nil {
		server.fail(writer, err)
		return
	}
	var input struct {
		Name     *string   `json:"name"`
		Statuses []string  `json:"statuses"`
		Labels   *[]string `json:"labels"`
		Archived *bool     `json:"archived"`
	}
	if err := decode(writer, request, &input); err != nil {
		server.fail(writer, err)
		return
	}
	if (input.Name == nil) != (input.Statuses == nil) || (input.Name == nil && input.Labels == nil && input.Archived == nil) {
		server.fail(writer, &problem{400, "Provide name and statuses together, or labels, or an archived flag"})
		return
	}
	if input.Name != nil {
		*input.Name = strings.TrimSpace(*input.Name)
		if !validText(*input.Name, NameBytesMax, true) {
			server.fail(writer, &problem{400, "Project name required (100 bytes max)"})
			return
		}
		if err := validateStatuses(input.Statuses); err != nil {
			server.fail(writer, err)
			return
		}
	}
	var requestedLabels []string
	if input.Labels != nil {
		requestedLabels, err = validateProjectLabels(*input.Labels)
		if err != nil {
			server.fail(writer, err)
			return
		}
	}
	label, err := actor(request)
	if err != nil {
		server.fail(writer, err)
		return
	}
	value, err := server.store.mutate(request.Context(), projectID, nil, "project.updated", label, func(transaction *sql.Tx) (any, error) {
		project, err := readProject(transaction.QueryRowContext(request.Context(), "SELECT "+projectColumns+" FROM projects WHERE id=?", projectID))
		if err != nil {
			return nil, err
		}
		if project.Version != version {
			return nil, conflict
		}
		previousLabels := project.Labels
		if input.Name != nil {
			project.Name = *input.Name
			project.Statuses = input.Statuses
		}
		if input.Labels != nil {
			project.Labels = requestedLabels
		}
		if input.Archived != nil {
			project.Archived = *input.Archived
		}
		rows, err := transaction.QueryContext(request.Context(), "SELECT DISTINCT status FROM tickets WHERE project_id=? LIMIT ?", projectID, StatusesMax)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var status string
			if err := rows.Scan(&status); err != nil {
				rows.Close()
				return nil, err
			}
			if !slices.Contains(project.Statuses, status) {
				rows.Close()
				return nil, &problem{409, "Move tickets before removing their status"}
			}
		}
		err = errors.Join(rows.Err(), rows.Close())
		if err != nil {
			return nil, err
		}
		if input.Labels != nil {
			for _, retired := range previousLabels {
				if slices.Contains(project.Labels, retired) {
					continue
				}
				var used int64
				err := transaction.QueryRowContext(request.Context(), `SELECT id FROM tickets WHERE project_id=? AND EXISTS (SELECT 1 FROM json_each(tickets.labels) WHERE value=?) LIMIT 1`, projectID, retired).Scan(&used)
				if err == nil {
					return nil, &problem{409, "Remove label " + retired + " from its tickets before deleting it from the project"}
				}
				if !errors.Is(err, sql.ErrNoRows) {
					return nil, err
				}
			}
		}
		statuses, err := json.Marshal(project.Statuses)
		if err != nil {
			return nil, err
		}
		projectLabels, err := json.Marshal(project.Labels)
		if err != nil {
			return nil, err
		}
		if _, err := transaction.ExecContext(request.Context(), "UPDATE projects SET name=?,statuses=?,labels=?,archived=?,version=version+1 WHERE id=?", project.Name, string(statuses), string(projectLabels), project.Archived, projectID); err != nil {
			return nil, err
		}
		project.Version++
		return project, nil
	})
	if err != nil {
		server.fail(writer, err)
		return
	}
	server.send(writer, 200, value)
}

func (server *Server) tickets(writer http.ResponseWriter, request *http.Request) {
	projectID, _, err := identifiers(request)
	if err != nil {
		server.fail(writer, err)
		return
	}
	after, limit, err := page(request)
	if err != nil {
		server.fail(writer, err)
		return
	}
	search := request.URL.Query().Get("q")
	if !validText(search, TitleBytesMax, false) {
		server.fail(writer, &problem{400, "Search is too long"})
		return
	}
	if _, err := readProject(server.store.database.QueryRowContext(request.Context(), "SELECT "+projectColumns+" FROM projects WHERE id=?", projectID)); err != nil {
		server.fail(writer, err)
		return
	}
	archiveFilter := false
	if value := request.URL.Query().Get("archived"); value != "" {
		if value != "true" && value != "false" {
			server.fail(writer, &problem{400, "archived must be true or false"})
			return
		}
		archiveFilter = value == "true"
	}
	epicFilter := int64(0)
	if value := request.URL.Query().Get("epic"); value != "" {
		parsed, err := strconv.ParseInt(value, 10, 64)
		if err != nil || parsed <= 0 {
			server.fail(writer, &problem{400, "epic must be a positive integer"})
			return
		}
		epicFilter = parsed
	}
	labelFilter := ""
	if value := request.URL.Query().Get("label"); value != "" {
		canonical, ok := normalizeLabel(value)
		if !ok {
			server.fail(writer, &problem{400, "label must be 1–32 bytes of letters, digits, or single hyphens"})
			return
		}
		labelFilter = canonical
	}
	query := "SELECT " + ticketColumns + " FROM tickets WHERE project_id=? AND id>? AND (?='' OR instr(lower(title),lower(?))>0) AND archived=? AND (?='' OR EXISTS (SELECT 1 FROM json_each(tickets.labels) WHERE value=?)) AND (?=0 OR epic_id=?)"
	arguments := []any{projectID, after, search, search, archiveFilter, labelFilter, labelFilter, epicFilter, epicFilter}
	if value, supplied := request.URL.Query()["parent_id"]; supplied {
		if len(value) != 1 {
			server.fail(writer, &problem{400, "Supply one positive parent_id"})
			return
		}
		parentID, err := strconv.ParseInt(value[0], 10, 64)
		if err != nil || parentID <= 0 {
			server.fail(writer, &problem{400, "parent_id must be a positive integer"})
			return
		}
		if _, err := readTicket(server.store.database.QueryRowContext(request.Context(), "SELECT "+ticketColumns+" FROM tickets WHERE project_id=? AND id=?", projectID, parentID)); err != nil {
			server.fail(writer, err)
			return
		}
		query += " AND parent_id=?"
		arguments = append(arguments, parentID)
	}
	arguments = append(arguments, limit)
	rows, err := server.store.database.QueryContext(request.Context(), query+" ORDER BY id LIMIT ?", arguments...)
	if err != nil {
		server.fail(writer, err)
		return
	}
	defer rows.Close()
	items := []Ticket{}
	for rows.Next() {
		ticket, err := readTicket(rows)
		if err != nil {
			server.fail(writer, err)
			return
		}
		items = append(items, ticket)
		after = ticket.ID
	}
	if err := rows.Err(); err != nil {
		server.fail(writer, err)
		return
	}
	server.send(writer, 200, map[string]any{"items": items, "next_cursor": after})
}

func (server *Server) ticket(writer http.ResponseWriter, request *http.Request) {
	projectID, ticketID, err := identifiers(request)
	if err != nil {
		server.fail(writer, err)
		return
	}
	ticket, err := readTicket(server.store.database.QueryRowContext(request.Context(), "SELECT "+ticketColumns+" FROM tickets WHERE project_id=? AND id=?", projectID, ticketID))
	if err != nil {
		server.fail(writer, err)
		return
	}
	writer.Header().Set("ETag", strconv.Quote(strconv.FormatInt(ticket.Version, 10)))
	server.send(writer, 200, ticket)
}

type ticketInput struct {
	Title       *string         `json:"title"`
	Description *string         `json:"description"`
	Status      *string         `json:"status"`
	Archived    *bool           `json:"archived"`
	Assignee    *string         `json:"assignee"`
	Labels      *[]string       `json:"labels"`
	ParentID    json.RawMessage `json:"parent_id"`
	EpicID      json.RawMessage `json:"epic_id"`
}

// parseEpicID distinguishes an absent epic from an explicit null (clear it).
func parseEpicID(raw json.RawMessage) (*int64, bool, error) {
	if len(raw) == 0 {
		return nil, false, nil
	}
	var value *int64
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil, true, &problem{400, "epic_id must be a positive integer or null"}
	}
	if value != nil && *value <= 0 {
		return nil, true, &problem{400, "epic_id must be a positive integer or null"}
	}
	return value, true, nil
}

func validateTicket(input ticketInput) error {
	if input.Assignee != nil {
		*input.Assignee = strings.TrimSpace(*input.Assignee)
		if !validText(*input.Assignee, AssigneeBytesMax, false) {
			return &problem{400, "Assignee must fit within 100 UTF-8 bytes"}
		}
	}
	if input.Title != nil && !validText(*input.Title, TitleBytesMax, true) {
		return &problem{400, "Title required (200 bytes max)"}
	}
	if input.Description != nil && !validText(*input.Description, TextBytesMax, false) {
		return &problem{400, "Description exceeds 16000 bytes"}
	}
	if input.Status != nil && !validText(*input.Status, NameBytesMax, true) {
		return &problem{400, "Invalid status"}
	}
	return nil
}

func (server *Server) createTicket(writer http.ResponseWriter, request *http.Request) {
	projectID, _, err := identifiers(request)
	if err != nil {
		server.fail(writer, err)
		return
	}
	var input ticketInput
	if err := decode(writer, request, &input); err != nil {
		server.fail(writer, err)
		return
	}
	var parentID *int64
	if len(input.ParentID) > 0 {
		if err := json.Unmarshal(input.ParentID, &parentID); err != nil || (parentID != nil && *parentID <= 0) {
			server.fail(writer, &problem{400, "parent_id must be a positive integer or null"})
			return
		}
	}
	if input.Archived != nil {
		server.fail(writer, &problem{400, "Archive existing tickets using PATCH"})
		return
	}
	if input.Title == nil {
		server.fail(writer, &problem{400, "Title is required"})
		return
	}
	if err := validateTicket(input); err != nil {
		server.fail(writer, err)
		return
	}
	label, err := actor(request)
	if err != nil {
		server.fail(writer, err)
		return
	}
	caller, err := session(request)
	if err != nil {
		server.fail(writer, err)
		return
	}
	ownerMode := "open"
	if caller != "" {
		ownerMode = "scoped"
	}
	value, err := server.store.mutate(request.Context(), projectID, nil, "ticket.created", label, func(transaction *sql.Tx) (any, error) {
		project, err := readProject(transaction.QueryRowContext(request.Context(), "SELECT "+projectColumns+" FROM projects WHERE id=?", projectID))
		if err != nil {
			return nil, err
		}
		if parentID != nil {
			parent, err := readTicket(transaction.QueryRowContext(request.Context(), "SELECT "+ticketColumns+" FROM tickets WHERE project_id=? AND id=?", projectID, *parentID))
			if err != nil {
				return nil, err
			}
			if parent.ParentID != nil {
				return nil, &problem{400, "Subtickets cannot have subtickets; choose a top-level parent"}
			}
		}
		status := project.Statuses[0]
		if input.Status != nil {
			status = *input.Status
		}
		if !slices.Contains(project.Statuses, status) {
			return nil, &problem{400, "Status does not belong to this project"}
		}
		epicID, epicSupplied, err := parseEpicID(input.EpicID)
		if err != nil {
			return nil, err
		}
		if epicSupplied && epicID != nil {
			epic, err := readEpic(transaction.QueryRowContext(request.Context(), "SELECT "+epicColumns+" FROM epics WHERE project_id=? AND id=?", projectID, *epicID))
			if err != nil {
				return nil, err
			}
			if epic.Archived {
				return nil, &problem{400, "Archived epics cannot receive new tickets"}
			}
		}
		labels := []string{}
		if input.Labels != nil {
			labels, err = validateTicketLabels(*input.Labels, project.Labels)
			if err != nil {
				return nil, err
			}
		}
		var count int
		if err := transaction.QueryRowContext(request.Context(), "SELECT COUNT(*) FROM tickets").Scan(&count); err != nil {
			return nil, err
		}
		if count >= TicketsMax {
			return nil, capacity
		}
		description := ""
		if input.Description != nil {
			description = *input.Description
		}
		assignee := ""
		if input.Assignee != nil {
			assignee = *input.Assignee
		}
		storedLabels, err := json.Marshal(labels)
		if err != nil {
			return nil, err
		}
		createdAt := time.Now().UTC().Format(time.RFC3339Nano)
		result, err := transaction.ExecContext(request.Context(), "INSERT INTO tickets(project_id,title,description,status,created_at,updated_at,assignee,parent_id,labels,owner_mode,owner_session,epic_id) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)", projectID, strings.TrimSpace(*input.Title), description, status, createdAt, createdAt, assignee, parentID, string(storedLabels), ownerMode, caller, epicID)
		if err != nil {
			return nil, err
		}
		id, err := result.LastInsertId()
		return Ticket{ID: id, ProjectID: projectID, Title: strings.TrimSpace(*input.Title), Description: description, Status: status, Version: 1, CreatedAt: createdAt, UpdatedAt: createdAt, Assignee: assignee, ParentID: parentID, Labels: labels, OwnerMode: ownerMode, OwnerSession: caller, EpicID: epicID}, err
	})
	if err != nil {
		server.fail(writer, err)
		return
	}
	server.send(writer, 201, value)
}

func (server *Server) updateTicket(writer http.ResponseWriter, request *http.Request) {
	projectID, ticketID, err := identifiers(request)
	if err != nil {
		server.fail(writer, err)
		return
	}
	version, err := expectedVersion(request)
	if err != nil {
		server.fail(writer, err)
		return
	}
	var input ticketInput
	if err := decode(writer, request, &input); err != nil {
		server.fail(writer, err)
		return
	}
	if len(input.ParentID) > 0 {
		server.fail(writer, &problem{400, "Parent is fixed at creation; existing tickets cannot be reparented"})
		return
	}
	if input.Title == nil && input.Description == nil && input.Status == nil && input.Archived == nil && input.Assignee == nil && input.Labels == nil && len(input.EpicID) == 0 {
		server.fail(writer, &problem{400, "No ticket fields supplied"})
		return
	}
	if err := validateTicket(input); err != nil {
		server.fail(writer, err)
		return
	}
	label, err := actor(request)
	if err != nil {
		server.fail(writer, err)
		return
	}
	caller, err := session(request)
	if err != nil {
		server.fail(writer, err)
		return
	}
	value, err := server.store.mutate(request.Context(), projectID, &ticketID, "ticket.updated", label, func(transaction *sql.Tx) (any, error) {
		ticket, err := readTicket(transaction.QueryRowContext(request.Context(), "SELECT "+ticketColumns+" FROM tickets WHERE project_id=? AND id=?", projectID, ticketID))
		if err != nil {
			return nil, err
		}
		if ticket.Version != version {
			return nil, conflict
		}
		if ticket.OwnerMode == "scoped" && ticket.OwnerSession != caller {
			return nil, ownerLocked(ticket)
		}
		if input.Title != nil {
			ticket.Title = strings.TrimSpace(*input.Title)
		}
		if input.Description != nil {
			ticket.Description = *input.Description
		}
		if input.Status != nil || input.Labels != nil {
			project, err := readProject(transaction.QueryRowContext(request.Context(), "SELECT "+projectColumns+" FROM projects WHERE id=?", projectID))
			if err != nil {
				return nil, err
			}
			if input.Status != nil {
				if !slices.Contains(project.Statuses, *input.Status) {
					return nil, &problem{400, "Status does not belong to this project"}
				}
				ticket.Status = *input.Status
			}
			if input.Labels != nil {
				ticket.Labels, err = validateTicketLabels(*input.Labels, project.Labels)
				if err != nil {
					return nil, err
				}
			}
		}
		if input.Archived != nil {
			ticket.Archived = *input.Archived
		}
		if input.Assignee != nil {
			ticket.Assignee = *input.Assignee
		}
		epicID, epicSupplied, err := parseEpicID(input.EpicID)
		if err != nil {
			return nil, err
		}
		if epicSupplied {
			if epicID != nil {
				epic, err := readEpic(transaction.QueryRowContext(request.Context(), "SELECT "+epicColumns+" FROM epics WHERE project_id=? AND id=?", projectID, *epicID))
				if err != nil {
					return nil, err
				}
				if epic.Archived {
					return nil, &problem{400, "Archived epics cannot receive tickets"}
				}
			}
			ticket.EpicID = epicID
		}
		ticket.Version++
		ticket.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
		storedLabels, err := json.Marshal(ticket.Labels)
		if err != nil {
			return nil, err
		}
		_, err = transaction.ExecContext(request.Context(), "UPDATE tickets SET title=?,description=?,status=?,version=?,updated_at=?,archived=?,assignee=?,labels=?,epic_id=? WHERE project_id=? AND id=?", ticket.Title, ticket.Description, ticket.Status, ticket.Version, ticket.UpdatedAt, ticket.Archived, ticket.Assignee, string(storedLabels), ticket.EpicID, projectID, ticketID)
		return ticket, err
	})
	if err != nil {
		server.fail(writer, err)
		return
	}
	server.send(writer, 200, value)
}

// updateTicketOwner is the human override: it is deliberately not gated by the scoped
// owner, because the point of the switch is to unlock a ticket whose session is gone.
// Like every endpoint it is unauthenticated; clients are expected to use it from the UI.
func (server *Server) updateTicketOwner(writer http.ResponseWriter, request *http.Request) {
	projectID, ticketID, err := identifiers(request)
	if err != nil {
		server.fail(writer, err)
		return
	}
	version, err := expectedVersion(request)
	if err != nil {
		server.fail(writer, err)
		return
	}
	var input struct {
		Mode    string `json:"mode"`
		Session string `json:"session"`
	}
	if err := decode(writer, request, &input); err != nil {
		server.fail(writer, err)
		return
	}
	mode := strings.TrimSpace(input.Mode)
	if mode != "open" && mode != "scoped" {
		server.fail(writer, &problem{400, "Ownership mode must be open or scoped"})
		return
	}
	owner := strings.TrimSpace(input.Session)
	if mode == "scoped" && !validSession(owner) {
		server.fail(writer, &problem{400, "Scoped ownership needs a session label of 1-100 bytes"})
		return
	}
	if mode == "open" {
		owner = ""
	}
	label, err := actor(request)
	if err != nil {
		server.fail(writer, err)
		return
	}
	value, err := server.store.mutate(request.Context(), projectID, &ticketID, "ticket.owner_changed", label, func(transaction *sql.Tx) (any, error) {
		ticket, err := readTicket(transaction.QueryRowContext(request.Context(), "SELECT "+ticketColumns+" FROM tickets WHERE project_id=? AND id=?", projectID, ticketID))
		if err != nil {
			return nil, err
		}
		if ticket.Version != version {
			return nil, conflict
		}
		ticket.OwnerMode = mode
		ticket.OwnerSession = owner
		ticket.Version++
		ticket.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
		_, err = transaction.ExecContext(request.Context(), "UPDATE tickets SET owner_mode=?,owner_session=?,version=?,updated_at=? WHERE project_id=? AND id=?", ticket.OwnerMode, ticket.OwnerSession, ticket.Version, ticket.UpdatedAt, projectID, ticketID)
		return ticket, err
	})
	if err != nil {
		server.fail(writer, err)
		return
	}
	server.send(writer, 200, value)
}

func (server *Server) comments(writer http.ResponseWriter, request *http.Request) {
	projectID, ticketID, err := identifiers(request)
	if err != nil {
		server.fail(writer, err)
		return
	}
	after, limit, err := page(request)
	if err != nil {
		server.fail(writer, err)
		return
	}
	if _, err := readTicket(server.store.database.QueryRowContext(request.Context(), "SELECT "+ticketColumns+" FROM tickets WHERE project_id=? AND id=?", projectID, ticketID)); err != nil {
		server.fail(writer, err)
		return
	}
	rows, err := server.store.database.QueryContext(request.Context(), "SELECT id,ticket_id,body,actor,created_at FROM comments WHERE ticket_id=? AND id>? ORDER BY id LIMIT ?", ticketID, after, limit)
	if err != nil {
		server.fail(writer, err)
		return
	}
	defer rows.Close()
	items := []Comment{}
	for rows.Next() {
		var comment Comment
		if err := rows.Scan(&comment.ID, &comment.TicketID, &comment.Body, &comment.Actor, &comment.CreatedAt); err != nil {
			server.fail(writer, err)
			return
		}
		items = append(items, comment)
		after = comment.ID
	}
	if err := rows.Err(); err != nil {
		server.fail(writer, err)
		return
	}
	server.send(writer, 200, map[string]any{"items": items, "next_cursor": after})
}

func (server *Server) createComment(writer http.ResponseWriter, request *http.Request) {
	projectID, ticketID, err := identifiers(request)
	if err != nil {
		server.fail(writer, err)
		return
	}
	version, err := expectedVersion(request)
	if err != nil {
		server.fail(writer, err)
		return
	}
	var input struct {
		Body string `json:"body"`
	}
	if err := decode(writer, request, &input); err != nil {
		server.fail(writer, err)
		return
	}
	if !validText(input.Body, TextBytesMax, true) || utf8.RuneCountInString(input.Body) > CommentCharactersMax {
		server.fail(writer, &problem{400, "Comment required (2000 characters max)"})
		return
	}
	label, err := actor(request)
	if err != nil {
		server.fail(writer, err)
		return
	}
	value, err := server.store.mutate(request.Context(), projectID, &ticketID, "comment.created", label, func(transaction *sql.Tx) (any, error) {
		ticket, err := readTicket(transaction.QueryRowContext(request.Context(), "SELECT "+ticketColumns+" FROM tickets WHERE project_id=? AND id=?", projectID, ticketID))
		if err != nil {
			return nil, err
		}
		if ticket.Version != version {
			return nil, conflict
		}
		createdAt := time.Now().UTC().Format(time.RFC3339Nano)
		result, err := transaction.ExecContext(request.Context(), "INSERT INTO comments(ticket_id,body,actor,created_at) VALUES(?,?,?,?)", ticketID, input.Body, label, createdAt)
		if err != nil {
			return nil, err
		}
		id, err := result.LastInsertId()
		if err != nil {
			return nil, err
		}
		if _, err := transaction.ExecContext(request.Context(), "UPDATE tickets SET version=version+1,updated_at=? WHERE id=? AND project_id=?", createdAt, ticketID, projectID); err != nil {
			return nil, err
		}
		return map[string]any{"comment": Comment{ID: id, TicketID: ticketID, Body: input.Body, Actor: label, CreatedAt: createdAt}, "ticket_version": version + 1}, nil
	})
	if err != nil {
		server.fail(writer, err)
		return
	}
	server.send(writer, 201, value)
}

func (server *Server) epics(writer http.ResponseWriter, request *http.Request) {
	projectID, _, err := identifiers(request)
	if err != nil {
		server.fail(writer, err)
		return
	}
	if _, err := readProject(server.store.database.QueryRowContext(request.Context(), "SELECT "+projectColumns+" FROM projects WHERE id=?", projectID)); err != nil {
		server.fail(writer, err)
		return
	}
	archived := request.URL.Query().Get("archived") == "true"
	rows, err := server.store.database.QueryContext(request.Context(), "SELECT "+epicColumns+" FROM epics WHERE project_id=? AND archived=? ORDER BY name LIMIT ?", projectID, archived, EpicsMax)
	if err != nil {
		server.fail(writer, err)
		return
	}
	defer rows.Close()
	items := []Epic{}
	for rows.Next() {
		epic, err := readEpic(rows)
		if err != nil {
			server.fail(writer, err)
			return
		}
		items = append(items, epic)
	}
	if err := rows.Err(); err != nil {
		server.fail(writer, err)
		return
	}
	server.send(writer, 200, map[string]any{"items": items, "next_cursor": int64(0)})
}

type epicInput struct {
	Name        *string `json:"name"`
	Description *string `json:"description"`
	Archived    *bool   `json:"archived"`
}

func (server *Server) createEpic(writer http.ResponseWriter, request *http.Request) {
	projectID, _, err := identifiers(request)
	if err != nil {
		server.fail(writer, err)
		return
	}
	var input epicInput
	if err := decode(writer, request, &input); err != nil {
		server.fail(writer, err)
		return
	}
	if input.Name == nil {
		server.fail(writer, &problem{400, "Epic name is required"})
		return
	}
	name := strings.TrimSpace(*input.Name)
	if !validText(name, EpicNameBytesMax, true) {
		server.fail(writer, &problem{400, "Epic names must be 1-100 bytes"})
		return
	}
	description := ""
	if input.Description != nil {
		description = *input.Description
	}
	if !validText(description, EpicDescriptionBytesMax, false) {
		server.fail(writer, &problem{400, "Epic descriptions must be at most 2000 bytes"})
		return
	}
	if input.Archived != nil {
		server.fail(writer, &problem{400, "Create epics active; archive them with PATCH"})
		return
	}
	label, err := actor(request)
	if err != nil {
		server.fail(writer, err)
		return
	}
	value, err := server.store.mutate(request.Context(), projectID, nil, "epic.created", label, func(transaction *sql.Tx) (any, error) {
		if _, err := readProject(transaction.QueryRowContext(request.Context(), "SELECT "+projectColumns+" FROM projects WHERE id=?", projectID)); err != nil {
			return nil, err
		}
		var count int
		if err := transaction.QueryRowContext(request.Context(), "SELECT COUNT(*) FROM epics WHERE project_id=?", projectID).Scan(&count); err != nil {
			return nil, err
		}
		if count >= EpicsMax {
			return nil, capacity
		}
		createdAt := time.Now().UTC().Format(time.RFC3339Nano)
		result, err := transaction.ExecContext(request.Context(), "INSERT INTO epics(project_id,name,description,version,created_at,archived) VALUES(?,?,?,?,?,0)", projectID, name, description, 1, createdAt)
		if err != nil {
			if databaseProblem(err) != nil {
				return nil, &problem{409, "An epic with that name already exists in this project"}
			}
			return nil, err
		}
		id, err := result.LastInsertId()
		if err != nil {
			return nil, err
		}
		return Epic{ID: id, ProjectID: projectID, Name: name, Description: description, Version: 1, CreatedAt: createdAt, Archived: false}, nil
	})
	if err != nil {
		server.fail(writer, err)
		return
	}
	server.send(writer, 201, value)
}

func (server *Server) updateEpic(writer http.ResponseWriter, request *http.Request) {
	projectID, _, err := identifiers(request)
	if err != nil {
		server.fail(writer, err)
		return
	}
	epicID, err := strconv.ParseInt(request.PathValue("epic"), 10, 64)
	if err != nil || epicID <= 0 {
		server.fail(writer, &problem{400, "Invalid epic ID"})
		return
	}
	version, err := expectedVersion(request)
	if err != nil {
		server.fail(writer, err)
		return
	}
	var input epicInput
	if err := decode(writer, request, &input); err != nil {
		server.fail(writer, err)
		return
	}
	if input.Name == nil && input.Description == nil && input.Archived == nil {
		server.fail(writer, &problem{400, "No epic fields supplied"})
		return
	}
	if input.Name != nil {
		name := strings.TrimSpace(*input.Name)
		if !validText(name, EpicNameBytesMax, true) {
			server.fail(writer, &problem{400, "Epic names must be 1-100 bytes"})
			return
		}
		input.Name = &name
	}
	if input.Description != nil && !validText(*input.Description, EpicDescriptionBytesMax, false) {
		server.fail(writer, &problem{400, "Epic descriptions must be at most 2000 bytes"})
		return
	}
	label, err := actor(request)
	if err != nil {
		server.fail(writer, err)
		return
	}
	value, err := server.store.mutate(request.Context(), projectID, nil, "epic.updated", label, func(transaction *sql.Tx) (any, error) {
		epic, err := readEpic(transaction.QueryRowContext(request.Context(), "SELECT "+epicColumns+" FROM epics WHERE project_id=? AND id=?", projectID, epicID))
		if err != nil {
			return nil, err
		}
		if epic.Version != version {
			return nil, conflict
		}
		if input.Name != nil {
			epic.Name = *input.Name
		}
		if input.Description != nil {
			epic.Description = *input.Description
		}
		if input.Archived != nil {
			epic.Archived = *input.Archived
		}
		epic.Version++
		if _, err := transaction.ExecContext(request.Context(), "UPDATE epics SET name=?,description=?,archived=?,version=? WHERE project_id=? AND id=?", epic.Name, epic.Description, epic.Archived, epic.Version, projectID, epicID); err != nil {
			if databaseProblem(err) != nil {
				return nil, &problem{409, "An epic with that name already exists in this project"}
			}
			return nil, err
		}
		return epic, nil
	})
	if err != nil {
		server.fail(writer, err)
		return
	}
	server.send(writer, 200, value)
}

// Attachments carry bytes, so they are read and written outside the JSON codec and never
// bump the ticket version: an image is content, not a state transition.
func (server *Server) attachments(writer http.ResponseWriter, request *http.Request) {
	projectID, ticketID, err := identifiers(request)
	if err != nil {
		server.fail(writer, err)
		return
	}
	after, limit, err := page(request)
	if err != nil {
		server.fail(writer, err)
		return
	}
	if _, err := readTicket(server.store.database.QueryRowContext(request.Context(), "SELECT "+ticketColumns+" FROM tickets WHERE project_id=? AND id=?", projectID, ticketID)); err != nil {
		server.fail(writer, err)
		return
	}
	rows, err := server.store.database.QueryContext(request.Context(), "SELECT id,project_id,ticket_id,filename,content_type,bytes,sha256,actor,created_at FROM attachments WHERE ticket_id=? AND id>? ORDER BY id LIMIT ?", ticketID, after, limit)
	if err != nil {
		server.fail(writer, err)
		return
	}
	defer rows.Close()
	items := []Attachment{}
	for rows.Next() {
		attachment, err := scanAttachment(rows, nil)
		if err != nil {
			server.fail(writer, err)
			return
		}
		attachment.URL = server.attachmentURL(projectID, ticketID, attachment.ID)
		items = append(items, attachment)
		after = attachment.ID
	}
	if err := rows.Err(); err != nil {
		server.fail(writer, err)
		return
	}
	server.send(writer, 200, map[string]any{"items": items, "next_cursor": after})
}

func (server *Server) createAttachment(writer http.ResponseWriter, request *http.Request) {
	projectID, ticketID, err := identifiers(request)
	if err != nil {
		server.fail(writer, err)
		return
	}
	if _, err := readTicket(server.store.database.QueryRowContext(request.Context(), "SELECT "+ticketColumns+" FROM tickets WHERE project_id=? AND id=?", projectID, ticketID)); err != nil {
		server.fail(writer, err)
		return
	}
	filename := strings.TrimSpace(request.URL.Query().Get("filename"))
	if filename == "" {
		filename = "image"
	}
	if err := validateAttachmentFilename(filename); err != nil {
		server.fail(writer, err)
		return
	}
	data, err := io.ReadAll(http.MaxBytesReader(writer, request.Body, AttachmentBytesMax))
	if err != nil {
		var oversized *http.MaxBytesError
		if errors.As(err, &oversized) {
			server.fail(writer, &problem{413, "Images must be 5 MiB or smaller"})
			return
		}
		server.fail(writer, &problem{400, "Image upload could not be read"})
		return
	}
	contentType, err := attachmentContentType(data)
	if err != nil {
		server.fail(writer, err)
		return
	}
	digest := sha256.Sum256(data)
	label, err := actor(request)
	if err != nil {
		server.fail(writer, err)
		return
	}
	value, err := server.store.mutate(request.Context(), projectID, &ticketID, "attachment.created", label, func(transaction *sql.Tx) (any, error) {
		var count int
		if err := transaction.QueryRowContext(request.Context(), "SELECT COUNT(*) FROM attachments WHERE ticket_id=?", ticketID).Scan(&count); err != nil {
			return nil, err
		}
		if count >= AttachmentsPerTicketMax {
			return nil, &problem{409, "A ticket may have at most 8 images; remove one before adding another"}
		}
		createdAt := time.Now().UTC().Format(time.RFC3339Nano)
		result, err := transaction.ExecContext(request.Context(), "INSERT INTO attachments(project_id,ticket_id,filename,content_type,bytes,sha256,data,actor,created_at) VALUES(?,?,?,?,?,?,?,?,?)", projectID, ticketID, filename, contentType, len(data), hex.EncodeToString(digest[:]), data, label, createdAt)
		if err != nil {
			return nil, err
		}
		id, err := result.LastInsertId()
		if err != nil {
			return nil, err
		}
		return Attachment{ID: id, ProjectID: projectID, TicketID: ticketID, Filename: filename, ContentType: contentType, Bytes: int64(len(data)), SHA256: hex.EncodeToString(digest[:]), Actor: label, CreatedAt: createdAt, URL: server.attachmentURL(projectID, ticketID, id)}, nil
	})
	if err != nil {
		server.fail(writer, err)
		return
	}
	server.send(writer, 201, value)
}

func (server *Server) attachment(writer http.ResponseWriter, request *http.Request) {
	projectID, ticketID, attachmentID, err := attachmentIdentifiers(request)
	if err != nil {
		server.fail(writer, err)
		return
	}
	var data []byte
	attachment, err := scanAttachment(server.store.database.QueryRowContext(request.Context(), "SELECT id,project_id,ticket_id,filename,content_type,bytes,sha256,actor,created_at,data FROM attachments WHERE project_id=? AND ticket_id=? AND id=?", projectID, ticketID, attachmentID), &data)
	if errors.Is(err, sql.ErrNoRows) {
		server.fail(writer, notFound)
		return
	}
	if err != nil {
		server.fail(writer, err)
		return
	}
	// The digest identifies these immutable bytes, so conditional requests stay cheap.
	etag := `"` + attachment.SHA256 + `"`
	writer.Header().Set("Content-Type", attachment.ContentType)
	writer.Header().Set("Content-Disposition", mime.FormatMediaType("inline", map[string]string{"filename": attachment.Filename}))
	writer.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
	writer.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
	writer.Header().Set("ETag", etag)
	if request.Header.Get("If-None-Match") == etag {
		writer.WriteHeader(http.StatusNotModified)
		return
	}
	writer.Header().Set("Content-Length", strconv.Itoa(len(data)))
	writer.WriteHeader(http.StatusOK)
	if _, err := writer.Write(data); err != nil {
		slog.Warn("attachment response interrupted")
	}
}

func (server *Server) deleteAttachment(writer http.ResponseWriter, request *http.Request) {
	projectID, ticketID, attachmentID, err := attachmentIdentifiers(request)
	if err != nil {
		server.fail(writer, err)
		return
	}
	label, err := actor(request)
	if err != nil {
		server.fail(writer, err)
		return
	}
	value, err := server.store.mutate(request.Context(), projectID, &ticketID, "attachment.deleted", label, func(transaction *sql.Tx) (any, error) {
		attachment, err := scanAttachment(transaction.QueryRowContext(request.Context(), "SELECT id,project_id,ticket_id,filename,content_type,bytes,sha256,actor,created_at FROM attachments WHERE project_id=? AND ticket_id=? AND id=?", projectID, ticketID, attachmentID), nil)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, notFound
		}
		if err != nil {
			return nil, err
		}
		if _, err := transaction.ExecContext(request.Context(), "DELETE FROM attachments WHERE id=?", attachmentID); err != nil {
			return nil, err
		}
		attachment.URL = server.attachmentURL(projectID, ticketID, attachmentID)
		return attachment, nil
	})
	if err != nil {
		server.fail(writer, err)
		return
	}
	server.send(writer, 200, map[string]any{"deleted": true, "attachment": value})
}

func attachmentIdentifiers(request *http.Request) (int64, int64, int64, error) {
	projectID, ticketID, err := identifiers(request)
	if err != nil {
		return 0, 0, 0, err
	}
	attachmentID, err := strconv.ParseInt(request.PathValue("attachment"), 10, 64)
	if err != nil || attachmentID <= 0 {
		return 0, 0, 0, &problem{400, "Invalid attachment ID"}
	}
	return projectID, ticketID, attachmentID, nil
}

type attachmentScanner interface {
	Scan(dest ...any) error
}

// One column list keeps list, read, and delete in step; data is nil when bytes are not wanted.
func scanAttachment(row attachmentScanner, data *[]byte) (Attachment, error) {
	var attachment Attachment
	fields := []any{&attachment.ID, &attachment.ProjectID, &attachment.TicketID, &attachment.Filename, &attachment.ContentType, &attachment.Bytes, &attachment.SHA256, &attachment.Actor, &attachment.CreatedAt}
	if data != nil {
		fields = append(fields, data)
	}
	err := row.Scan(fields...)
	return attachment, err
}

func (server *Server) attachmentURL(projectID, ticketID, attachmentID int64) string {
	return fmt.Sprintf("%s/api/projects/%d/tickets/%d/attachments/%d", strings.TrimSuffix(server.origin.String(), "/"), projectID, ticketID, attachmentID)
}

func validateAttachmentFilename(filename string) error {
	if !validText(filename, AttachmentFilenameMax, true) || strings.ContainsAny(filename, "/\\") {
		return &problem{400, "Filename must be 1-120 bytes without slashes or control characters"}
	}
	for _, character := range filename {
		if unicode.IsControl(character) {
			return &problem{400, "Filename must be 1-120 bytes without slashes or control characters"}
		}
	}
	return nil
}

// Only decoded raster formats are accepted: SVG and HTML can carry script, and the
// declared type is derived from the bytes so a client cannot mislabel an upload.
func attachmentContentType(data []byte) (string, error) {
	expected := ""
	switch {
	case bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n")):
		expected = "png"
	case bytes.HasPrefix(data, []byte("\xff\xd8\xff")):
		expected = "jpeg"
	case bytes.HasPrefix(data, []byte("GIF87a")), bytes.HasPrefix(data, []byte("GIF89a")):
		expected = "gif"
	}
	if expected == "" {
		return "", &problem{415, "Only PNG, JPEG, or GIF images are supported"}
	}
	config, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || format != expected {
		return "", &problem{400, "Image data is damaged or does not match its file type"}
	}
	if config.Width <= 0 || config.Height <= 0 || config.Width > AttachmentDimensionMax || config.Height > AttachmentDimensionMax {
		return "", &problem{400, "Images must be between 1 and 12000 pixels per side"}
	}
	return "image/" + expected, nil
}

func (server *Server) events(writer http.ResponseWriter, request *http.Request) {
	projectID, ticketID, err := identifiers(request)
	if err != nil {
		server.fail(writer, err)
		return
	}
	after, limit, err := page(request)
	if err != nil {
		server.fail(writer, err)
		return
	}
	if ticketID != 0 {
		if _, err := readTicket(server.store.database.QueryRowContext(request.Context(), "SELECT "+ticketColumns+" FROM tickets WHERE project_id=? AND id=?", projectID, ticketID)); err != nil {
			server.fail(writer, err)
			return
		}
	} else {
		if _, err := readProject(server.store.database.QueryRowContext(request.Context(), "SELECT "+projectColumns+" FROM projects WHERE id=?", projectID)); err != nil {
			server.fail(writer, err)
			return
		}
	}
	query := "SELECT id,project_id,ticket_id,kind,actor,data,created_at FROM events WHERE project_id=? AND (?=0 OR ticket_id=?) AND id>? ORDER BY id LIMIT ?"
	arguments := []any{projectID, ticketID, ticketID, after, limit}
	if tail := request.URL.Query().Get("tail"); tail != "" {
		if tail != "true" || ticketID != 0 || after != 0 {
			server.fail(writer, &problem{400, "tail=true is only supported on project events without an after cursor"})
			return
		}
		query = "SELECT * FROM (SELECT id,project_id,ticket_id,kind,actor,data,created_at FROM events WHERE project_id=? ORDER BY id DESC LIMIT ?) ORDER BY id"
		arguments = []any{projectID, limit}
	}
	rows, err := server.store.database.QueryContext(request.Context(), query, arguments...)
	if err != nil {
		server.fail(writer, err)
		return
	}
	defer rows.Close()
	items := []Event{}
	for rows.Next() {
		var event Event
		var data string
		if err := rows.Scan(&event.ID, &event.ProjectID, &event.TicketID, &event.Kind, &event.Actor, &data, &event.CreatedAt); err != nil {
			server.fail(writer, err)
			return
		}
		event.Data = json.RawMessage(data)
		items = append(items, event)
		after = event.ID
	}
	if err := rows.Err(); err != nil {
		server.fail(writer, err)
		return
	}
	server.send(writer, 200, map[string]any{"items": items, "next_cursor": after})
}
