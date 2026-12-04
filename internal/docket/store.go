package docket

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/mattn/go-sqlite3"
)

const (
	ProjectsMax             = 128
	TicketsMax              = 10000
	EventsMax               = 250000
	PageSizeMax             = 100
	StatusesMax             = 12
	LabelsMax               = 32
	TicketLabelsMax         = 8
	LabelBytesMax           = 32
	NameBytesMax            = 100
	TitleBytesMax           = 200
	TextBytesMax            = 16000
	CommentCharactersMax    = 2000
	ActorBytesMax           = 80
	AssigneeBytesMax        = 100
	AttachmentBytesMax      = 5 * 1024 * 1024
	AttachmentsPerTicketMax = 8
	AttachmentFilenameMax   = 120
	AttachmentDimensionMax  = 12000
	SessionBytesMax         = 100
	EpicsMax                = 64
	EpicNameBytesMax        = 100
	EpicDescriptionBytesMax = 2000
	databasePagesMax        = 131072 // 512 MiB at the required 4096-byte page size; never silently discard history.
	queryTimeout            = 5 * time.Second
	schemaVersion           = 7
)

var defaultStatuses = []string{"To Do", "In Progress", "Blocked", "In Review", "Done"}

type Project struct {
	ID        int64    `json:"id"`
	Name      string   `json:"name"`
	Key       string   `json:"key"`
	Statuses  []string `json:"statuses"`
	Labels    []string `json:"labels"`
	Version   int64    `json:"version"`
	CreatedAt string   `json:"created_at"`
	Archived  bool     `json:"archived"`
}

// Epic groups tickets by initiative. It is not a work item: no status, no board column.
type Epic struct {
	ID          int64  `json:"id"`
	ProjectID   int64  `json:"project_id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Version     int64  `json:"version"`
	CreatedAt   string `json:"created_at"`
	Archived    bool   `json:"archived"`
}

type Ticket struct {
	ID          int64    `json:"id"`
	ProjectID   int64    `json:"project_id"`
	Title       string   `json:"title"`
	Description string   `json:"description"`
	Status      string   `json:"status"`
	Version     int64    `json:"version"`
	CreatedAt   string   `json:"created_at"`
	UpdatedAt   string   `json:"updated_at"`
	Archived    bool     `json:"archived"`
	Assignee    string   `json:"assignee"`
	ParentID    *int64   `json:"parent_id"`
	Labels      []string `json:"labels"`
	// Ownership is coordination, not authentication: the session label is caller-supplied.
	OwnerMode    string `json:"owner_mode"`
	OwnerSession string `json:"owner_session"`
	EpicID       *int64 `json:"epic_id"`
}

// Attachment metadata. Image bytes stay in the table but never travel in JSON or events.
type Attachment struct {
	ID          int64  `json:"id"`
	ProjectID   int64  `json:"project_id"`
	TicketID    int64  `json:"ticket_id"`
	Filename    string `json:"filename"`
	ContentType string `json:"content_type"`
	Bytes       int64  `json:"bytes"`
	SHA256      string `json:"sha256"`
	Actor       string `json:"actor"`
	CreatedAt   string `json:"created_at"`
	URL         string `json:"url"`
}

type Comment struct {
	ID        int64  `json:"id"`
	TicketID  int64  `json:"ticket_id"`
	Body      string `json:"body"`
	Actor     string `json:"actor"`
	CreatedAt string `json:"created_at"`
}

type Event struct {
	ID        int64           `json:"id"`
	ProjectID int64           `json:"project_id"`
	TicketID  *int64          `json:"ticket_id,omitempty"`
	Kind      string          `json:"kind"`
	Actor     string          `json:"actor"`
	Data      json.RawMessage `json:"data"`
	CreatedAt string          `json:"created_at"`
}

type problem struct {
	status  int
	message string
}

func (failure *problem) Error() string { return failure.message }

var (
	notFound = &problem{404, "Not found in this project"}
	conflict = &problem{409, "Changed since you loaded it. Reload before trying again."}
	capacity = &problem{503, "Storage limit reached; back up the database and review its limits."}
)

type Store struct{ database *sql.DB }

func Open(path string) (*Store, error) {
	if path == "" {
		return nil, errors.New("database path is required")
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("database path: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(absolute), 0700); err != nil {
		return nil, fmt.Errorf("database directory: %w", err)
	}
	file, err := os.OpenFile(absolute, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, fmt.Errorf("database file: %w", err)
	}
	if err := file.Close(); err != nil {
		return nil, fmt.Errorf("database file close: %w", err)
	}
	location := url.URL{Scheme: "file", Path: absolute}
	location.RawQuery = "_foreign_keys=on&_journal_mode=WAL&_synchronous=FULL&_busy_timeout=1000&_txlock=immediate"
	database, err := sql.Open("sqlite3", location.String())
	if err != nil {
		return nil, err
	}
	// A single writer serializes SQLite work; request deadlines bound pool waits.
	database.SetMaxOpenConns(1)
	database.SetMaxIdleConns(1)
	store := &Store{database: database}
	if err := store.initialize(); err != nil {
		return nil, errors.Join(err, database.Close())
	}
	return store, nil
}

func (store *Store) Close() error { return store.database.Close() }

func (store *Store) initialize() error {
	ctx, cancel := context.WithTimeout(context.Background(), queryTimeout)
	defer cancel()
	var version, pageSize int
	if err := store.database.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if version > schemaVersion {
		return errors.New("database schema is newer than this executable")
	}
	if err := store.database.QueryRowContext(ctx, "PRAGMA page_size").Scan(&pageSize); err != nil {
		return err
	}
	if pageSize != 4096 {
		return errors.New("unsupported database page size; expected 4096")
	}
	var pagesMax int64
	if err := store.database.QueryRowContext(ctx, fmt.Sprintf("PRAGMA max_page_count=%d", databasePagesMax)).Scan(&pagesMax); err != nil {
		return err
	}
	if pagesMax > databasePagesMax {
		return errors.New("database already exceeds the supported page limit")
	}
	if version == schemaVersion {
		return nil
	}
	transaction, err := store.database.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer rollback(transaction)
	if version == 1 {
		if _, err := transaction.ExecContext(ctx, `
ALTER TABLE projects ADD COLUMN archived INTEGER NOT NULL DEFAULT 0 CHECK(archived IN (0,1));
ALTER TABLE tickets ADD COLUMN archived INTEGER NOT NULL DEFAULT 0 CHECK(archived IN (0,1));
ALTER TABLE tickets ADD COLUMN assignee TEXT NOT NULL DEFAULT '';
PRAGMA user_version=2;`); err != nil {
			return err
		}
		version = 2
	}
	if version == 2 {
		if _, err := transaction.ExecContext(ctx, `
ALTER TABLE tickets ADD COLUMN parent_id INTEGER REFERENCES tickets(id) CHECK(parent_id > 0 AND parent_id <> id);
CREATE INDEX tickets_parent ON tickets(project_id,parent_id,id);
PRAGMA user_version=3;`); err != nil {
			return err
		}
		version = 3
	}
	if version == 3 {
		if _, err := transaction.ExecContext(ctx, `
ALTER TABLE projects ADD COLUMN labels TEXT NOT NULL DEFAULT '[]' CHECK(json_valid(labels));
ALTER TABLE tickets ADD COLUMN labels TEXT NOT NULL DEFAULT '[]' CHECK(json_valid(labels));
PRAGMA user_version=4;`); err != nil {
			return err
		}
		version = 4
	}
	if version == 4 {
		if _, err := transaction.ExecContext(ctx, `
CREATE TABLE attachments (
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 project_id INTEGER NOT NULL REFERENCES projects(id),
 ticket_id INTEGER NOT NULL REFERENCES tickets(id),
 filename TEXT NOT NULL,
 content_type TEXT NOT NULL,
 bytes INTEGER NOT NULL CHECK(bytes > 0),
 sha256 TEXT NOT NULL,
 data BLOB NOT NULL,
 actor TEXT NOT NULL,
 created_at TEXT NOT NULL
);
CREATE INDEX attachments_ticket ON attachments(ticket_id, id);
PRAGMA user_version=5;`); err != nil {
			return err
		}
		version = 5
	}
	if version == 5 {
		if _, err := transaction.ExecContext(ctx, `
ALTER TABLE tickets ADD COLUMN owner_mode TEXT NOT NULL DEFAULT 'open' CHECK(owner_mode IN ('open','scoped'));
ALTER TABLE tickets ADD COLUMN owner_session TEXT NOT NULL DEFAULT '';
PRAGMA user_version=6;`); err != nil {
			return err
		}
		version = 6
	}
	if version == 6 {
		if _, err := transaction.ExecContext(ctx, `
CREATE TABLE epics (
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 project_id INTEGER NOT NULL REFERENCES projects(id),
 name TEXT NOT NULL,
 description TEXT NOT NULL DEFAULT '',
 version INTEGER NOT NULL DEFAULT 1 CHECK(version > 0),
 created_at TEXT NOT NULL,
 archived INTEGER NOT NULL DEFAULT 0 CHECK(archived IN (0,1)),
 UNIQUE(project_id, name)
);
CREATE INDEX epics_project ON epics(project_id, id);
ALTER TABLE tickets ADD COLUMN epic_id INTEGER REFERENCES epics(id);
PRAGMA user_version=7;`); err != nil {
			return err
		}
		return transaction.Commit()
	}
	_, err = transaction.ExecContext(ctx, `
CREATE TABLE epics (
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 project_id INTEGER NOT NULL REFERENCES projects(id),
 name TEXT NOT NULL,
 description TEXT NOT NULL DEFAULT '',
 version INTEGER NOT NULL DEFAULT 1 CHECK(version > 0),
 created_at TEXT NOT NULL,
 archived INTEGER NOT NULL DEFAULT 0 CHECK(archived IN (0,1)),
 UNIQUE(project_id, name)
);
CREATE INDEX epics_project ON epics(project_id, id);
CREATE TABLE projects (
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 name TEXT NOT NULL,
 key TEXT NOT NULL UNIQUE,
 statuses TEXT NOT NULL CHECK(json_valid(statuses)),
 labels TEXT NOT NULL DEFAULT '[]' CHECK(json_valid(labels)),
 version INTEGER NOT NULL DEFAULT 1 CHECK(version > 0),
 created_at TEXT NOT NULL,
 archived INTEGER NOT NULL DEFAULT 0 CHECK(archived IN (0,1))
);
CREATE TABLE tickets (
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 project_id INTEGER NOT NULL REFERENCES projects(id),
 title TEXT NOT NULL,
 description TEXT NOT NULL,
 status TEXT NOT NULL,
 version INTEGER NOT NULL DEFAULT 1 CHECK(version > 0),
 created_at TEXT NOT NULL,
 updated_at TEXT NOT NULL,
 archived INTEGER NOT NULL DEFAULT 0 CHECK(archived IN (0,1)),
 assignee TEXT NOT NULL DEFAULT '',
 parent_id INTEGER REFERENCES tickets(id) CHECK(parent_id > 0 AND parent_id <> id),
 labels TEXT NOT NULL DEFAULT '[]' CHECK(json_valid(labels)),
 owner_mode TEXT NOT NULL DEFAULT 'open' CHECK(owner_mode IN ('open','scoped')),
 owner_session TEXT NOT NULL DEFAULT '',
 epic_id INTEGER REFERENCES epics(id)
);
CREATE INDEX tickets_project ON tickets(project_id, id);
CREATE INDEX tickets_parent ON tickets(project_id,parent_id,id);
CREATE TABLE comments (
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 ticket_id INTEGER NOT NULL REFERENCES tickets(id),
 body TEXT NOT NULL,
 actor TEXT NOT NULL,
 created_at TEXT NOT NULL
);
CREATE INDEX comments_ticket ON comments(ticket_id, id);
CREATE TABLE events (
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 project_id INTEGER NOT NULL REFERENCES projects(id),
 ticket_id INTEGER REFERENCES tickets(id),
 kind TEXT NOT NULL,
 actor TEXT NOT NULL,
 data TEXT NOT NULL CHECK(json_valid(data)),
 created_at TEXT NOT NULL
);
CREATE INDEX events_project ON events(project_id, id);
CREATE INDEX events_ticket ON events(ticket_id, id);
CREATE TABLE attachments (
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 project_id INTEGER NOT NULL REFERENCES projects(id),
 ticket_id INTEGER NOT NULL REFERENCES tickets(id),
 filename TEXT NOT NULL,
 content_type TEXT NOT NULL,
 bytes INTEGER NOT NULL CHECK(bytes > 0),
 sha256 TEXT NOT NULL,
 data BLOB NOT NULL,
 actor TEXT NOT NULL,
 created_at TEXT NOT NULL
);
CREATE INDEX attachments_ticket ON attachments(ticket_id, id);
PRAGMA user_version=7;`)
	if err != nil {
		return err
	}
	return transaction.Commit()
}

func (store *Store) mutate(ctx context.Context, projectID int64, ticketID *int64, kind, actor string, change func(*sql.Tx) (any, error)) (any, error) {
	transaction, err := store.database.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer rollback(transaction)
	value, err := change(transaction)
	if err != nil {
		return nil, err
	}
	if projectID == 0 {
		project, ok := value.(Project)
		if !ok {
			return nil, errors.New("project creation returned invalid event data")
		}
		projectID = project.ID
	}
	if ticket, ok := value.(Ticket); ok && ticketID == nil {
		ticketID = &ticket.ID
	}
	data, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	result, err := transaction.ExecContext(ctx, `INSERT INTO events(project_id,ticket_id,kind,actor,data,created_at)
SELECT ?,?,?,?,?,? WHERE (SELECT COALESCE(MAX(id),0) FROM events) < ?`, projectID, ticketID, kind, actor, string(data), time.Now().UTC().Format(time.RFC3339Nano), EventsMax)
	if err != nil {
		return nil, err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return nil, err
	}
	if count != 1 {
		return nil, capacity
	}
	if err := transaction.Commit(); err != nil {
		return nil, err
	}
	return value, nil
}

func rollback(transaction *sql.Tx) {
	if err := transaction.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
		slog.Error("database rollback failed")
	}
}

type rowReader interface{ Scan(...any) error }

func readProject(row rowReader) (Project, error) {
	var project Project
	var statuses, labels string
	if err := row.Scan(&project.ID, &project.Name, &project.Key, &statuses, &labels, &project.Version, &project.CreatedAt, &project.Archived); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return project, notFound
		}
		return project, err
	}
	if err := json.Unmarshal([]byte(statuses), &project.Statuses); err != nil {
		return project, err
	}
	if err := validateStatuses(project.Statuses); err != nil {
		return project, errors.New("invalid stored status configuration")
	}
	stored, err := decodeLabels(labels, LabelsMax)
	if err != nil {
		return project, errors.New("invalid stored project labels")
	}
	project.Labels = stored
	return project, nil
}

const epicColumns = "id,project_id,name,description,version,created_at,archived"

func readEpic(row rowReader) (Epic, error) {
	var epic Epic
	err := row.Scan(&epic.ID, &epic.ProjectID, &epic.Name, &epic.Description, &epic.Version, &epic.CreatedAt, &epic.Archived)
	if errors.Is(err, sql.ErrNoRows) {
		return epic, notFound
	}
	return epic, err
}

func readTicket(row rowReader) (Ticket, error) {
	var ticket Ticket
	var labels string
	err := row.Scan(&ticket.ID, &ticket.ProjectID, &ticket.Title, &ticket.Description, &ticket.Status, &ticket.Version, &ticket.CreatedAt, &ticket.UpdatedAt, &ticket.Archived, &ticket.Assignee, &ticket.ParentID, &labels, &ticket.OwnerMode, &ticket.OwnerSession, &ticket.EpicID)
	if errors.Is(err, sql.ErrNoRows) {
		return ticket, notFound
	}
	if err != nil {
		return ticket, err
	}
	stored, err := decodeLabels(labels, TicketLabelsMax)
	if err != nil {
		return ticket, errors.New("invalid stored ticket labels")
	}
	ticket.Labels = stored
	return ticket, nil
}

const projectColumns = "id,name,key,statuses,labels,version,created_at,archived"
const ticketColumns = "id,project_id,title,description,status,version,created_at,updated_at,archived,assignee,parent_id,labels,owner_mode,owner_session,epic_id"

func validText(value string, maximum int, required bool) bool {
	return utf8.ValidString(value) && len(value) <= maximum && !strings.ContainsRune(value, 0) && (!required || strings.TrimSpace(value) != "")
}

func validateStatuses(statuses []string) error {
	if len(statuses) == 0 || len(statuses) > StatusesMax {
		return &problem{400, "Choose between 1 and 12 statuses"}
	}
	seen := make(map[string]bool, len(statuses))
	for _, status := range statuses {
		if !validText(status, NameBytesMax, true) || status != strings.TrimSpace(status) || seen[status] {
			return &problem{400, "Status names must be nonempty, unique, trimmed, and at most 100 bytes"}
		}
		seen[status] = true
	}
	return nil
}

// Labels are a closed, project-scoped vocabulary. Normalizing case and spacing keeps a
// correctly named label from failing only because an agent capitalized it.
func normalizeLabel(label string) (string, bool) {
	canonical := strings.ToLower(strings.TrimSpace(label))
	if !validText(canonical, LabelBytesMax, true) {
		return "", false
	}
	previousHyphen := true // A leading hyphen must not be accepted.
	for _, character := range canonical {
		switch {
		case character >= 'a' && character <= 'z', character >= '0' && character <= '9':
			previousHyphen = false
		case character == '-' && !previousHyphen:
			previousHyphen = true
		default:
			return "", false
		}
	}
	return canonical, !previousHyphen
}

func validateProjectLabels(labels []string) ([]string, error) {
	if len(labels) > LabelsMax {
		return nil, &problem{400, fmt.Sprintf("A project may define at most %d labels", LabelsMax)}
	}
	canonical := make([]string, 0, len(labels))
	seen := make(map[string]bool, len(labels))
	for _, label := range labels {
		name, ok := normalizeLabel(label)
		if !ok {
			return nil, &problem{400, "Labels must be 1–32 bytes of letters, digits, or single hyphens, e.g. ui"}
		}
		if seen[name] {
			return nil, &problem{400, fmt.Sprintf("Label %q is listed twice", name)}
		}
		seen[name] = true
		canonical = append(canonical, name)
	}
	return canonical, nil
}

// validateTicketLabels rejects invented vocabulary and names the valid options so a client
// can correct itself without a second discovery read.
func validateTicketLabels(labels []string, allowed []string) ([]string, error) {
	if len(labels) > TicketLabelsMax {
		return nil, &problem{400, fmt.Sprintf("A ticket may have at most %d labels", TicketLabelsMax)}
	}
	permitted := make(map[string]bool, len(allowed))
	for _, label := range allowed {
		permitted[label] = true
	}
	canonical := make([]string, 0, len(labels))
	seen := make(map[string]bool, len(labels))
	unknownCount := 0
	unknown := make([]string, 0, len(labels))
	for _, label := range labels {
		name, ok := normalizeLabel(label)
		if !ok || !permitted[name] {
			unknownCount++
			if len(unknown) < TicketLabelsMax {
				// Bound the echo: a rejected value must not turn one error into an unbounded response.
				shown := []rune(strings.TrimSpace(label))
				if len(shown) > LabelBytesMax {
					shown = shown[:LabelBytesMax]
				}
				unknown = append(unknown, fmt.Sprintf("%q", string(shown)))
			}
			continue
		}
		if !seen[name] {
			seen[name] = true
			canonical = append(canonical, name)
		}
	}
	if unknownCount > 0 {
		message := "Unknown labels: " + strings.Join(unknown, ", ")
		if unknownCount > len(unknown) {
			message += fmt.Sprintf(" and %d more", unknownCount-len(unknown))
		}
		message += "."
		if len(allowed) == 0 {
			message += " This project defines no labels yet; add them in project settings first."
		} else {
			message += " This project defines: " + strings.Join(allowed, ", ") + "."
		}
		return nil, &problem{400, message}
	}
	return canonical, nil
}

func decodeLabels(raw string, maximum int) ([]string, error) {
	labels := []string{}
	if err := json.Unmarshal([]byte(raw), &labels); err != nil {
		return nil, err
	}
	if labels == nil {
		labels = []string{}
	}
	if len(labels) > maximum {
		return nil, errors.New("too many stored labels")
	}
	for _, label := range labels {
		if _, ok := normalizeLabel(label); !ok {
			return nil, errors.New("stored label is not canonical")
		}
	}
	return labels, nil
}

func databaseProblem(err error) error {
	var sqliteError sqlite3.Error
	if errors.As(err, &sqliteError) {
		switch sqliteError.Code {
		case sqlite3.ErrConstraint:
			return &problem{409, "That value conflicts with existing data"}
		case sqlite3.ErrBusy, sqlite3.ErrLocked:
			return &problem{503, "Database busy; try again later"}
		case sqlite3.ErrFull:
			return capacity
		}
	}
	return err
}

// VACUUM INTO reads a consistent snapshot, including committed WAL data.
func (store *Store) Backup(ctx context.Context, target string) error {
	absolute, err := filepath.Abs(target)
	if err != nil {
		return err
	}
	file, err := os.OpenFile(absolute, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if _, err := store.database.ExecContext(ctx, "VACUUM INTO ?", absolute); err != nil {
		return errors.Join(err, os.Remove(absolute))
	}
	return nil
}
