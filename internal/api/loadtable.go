package api

// Load Table: POST /v1/workspaces/{ws}/lakehouses/{id}/tables/{name}/load
//
// A long-running operation with no result body, as the reference documents it.
// A request the reference's own schema rejects is a 400; anything wrong with the
// files or the target table fails the operation. The reference documents no
// defaults and no error codes: the ones here (Overwrite, CSV with a header and a
// comma, `LoadTableFailed`) are this emulator's.
//
// The load runs before the 202 is written, so the operation only reports it.

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/calvinchengx/fabric-emulator/internal/auth"
	"github.com/calvinchengx/fabric-emulator/internal/store"
	"github.com/calvinchengx/fabric-emulator/internal/warehouse"
)

// The patterns below are the reference's, rewritten for RE2: `\w` there takes
// any letter, and the table name's lookahead ("not only digits") is its own
// expression.
var (
	loadTableName     = regexp.MustCompile(`^[a-zA-Z0-9_]{1,256}$`)
	loadAllDigits     = regexp.MustCompile(`^[0-9]+$`)
	loadRelativePath  = regexp.MustCompile(`^Files(/[\p{L}\p{N}_]([ \p{L}\p{N}_.\-]*[\p{L}\p{N}_.\-])?)*$`)
	loadFileExtension = regexp.MustCompile(`^[a-zA-Z0-9_\-]{1,16}$`)
)

type loadTableRequest struct {
	RelativePath  string `json:"relativePath"`
	PathType      string `json:"pathType"`
	FileExtension string `json:"fileExtension"`
	Mode          string `json:"mode"`
	Recursive     bool   `json:"recursive"`
	FormatOptions *struct {
		Format    string  `json:"format"`
		Header    *bool   `json:"header"`
		Delimiter *string `json:"delimiter"`
	} `json:"formatOptions"`
}

// loadPlan is a validated request.
type loadPlan struct {
	relativePath string
	folder       bool
	recursive    bool
	extension    string
	mode         string
	opts         warehouse.LoadOptions
}

func (req loadTableRequest) plan() (loadPlan, error) {
	p := loadPlan{
		relativePath: req.RelativePath,
		recursive:    req.Recursive,
		mode:         warehouse.WriteOverwrite,
		opts:         warehouse.LoadOptions{Format: warehouse.LoadCSV, Header: true, Delimiter: ','},
	}
	if !loadRelativePath.MatchString(req.RelativePath) {
		return p, errors.New("relativePath is required and must name a file or folder under Files")
	}
	switch req.PathType {
	case "File":
	case "Folder":
		p.folder = true
	default:
		return p, errors.New("pathType is required and must be File or Folder")
	}
	switch req.Mode {
	case "", "Overwrite":
	case "Append":
		p.mode = warehouse.WriteAppend
	default:
		return p, errors.New("mode must be Overwrite or Append")
	}
	if req.FileExtension != "" && !loadFileExtension.MatchString(req.FileExtension) {
		return p, errors.New("fileExtension is 1 to 16 letters, digits, underscores or hyphens, without the dot")
	}
	if f := req.FormatOptions; f != nil {
		switch f.Format {
		case warehouse.LoadCSV:
			if f.Header != nil {
				p.opts.Header = *f.Header
			}
			if f.Delimiter != nil && *f.Delimiter != "" {
				d, size := utf8.DecodeRuneInString(*f.Delimiter)
				if size != len(*f.Delimiter) {
					return p, errors.New("a delimiter of more than one character is not implemented")
				}
				if d == utf8.RuneError || strings.ContainsRune("()[]{}'\"\r\n", d) {
					return p, fmt.Errorf("%q cannot be a delimiter", *f.Delimiter)
				}
				p.opts.Delimiter = d
			}
		case warehouse.LoadParquet:
			p.opts.Format = warehouse.LoadParquet
		default:
			return p, errors.New("formatOptions.format must be Csv or Parquet")
		}
	}
	p.extension = req.FileExtension
	if p.extension == "" {
		p.extension = strings.ToLower(p.opts.Format)
	}
	return p, nil
}

func (a *API) loadTable(w http.ResponseWriter, r *http.Request, p *auth.Principal) {
	lh, ok := a.lakehouseFor(w, r, p, store.RoleContributor)
	if !ok {
		return
	}
	name := r.PathValue("table")
	if !loadTableName.MatchString(name) || loadAllDigits.MatchString(name) {
		writeErr(w, http.StatusBadRequest, "InvalidRequest",
			"A table name is 1 to 256 letters, digits and underscores, and not only digits.")
		return
	}
	var req loadTableRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "InvalidRequest", "The body is not a load table request.")
		return
	}
	plan, err := req.plan()
	if err != nil {
		writeErr(w, http.StatusBadRequest, "InvalidRequest", err.Error()+".")
		return
	}

	delay, failWith := a.nextOpFate()
	op := &store.Operation{Kind: "LoadTable", FailWith: failWith, CompleteAt: a.Store.Now() + delay}
	// An injected failure loads nothing: a failed operation leaves no table.
	if failWith == "" {
		err := a.runLoad(lh, name, plan)
		var refused *warehouse.DataError
		switch {
		case errors.As(err, &refused):
			op.FailWith, op.FailMessage = "LoadTableFailed", refused.Reason
		case err != nil:
			writeErr(w, http.StatusInternalServerError, "InternalError", err.Error())
			return
		}
	}
	a.acceptOperation(w, r, op)
}

func (a *API) runLoad(lh *store.Item, name string, plan loadPlan) error {
	a.loadMu.Lock()
	defer a.loadMu.Unlock()
	files, err := a.loadSources(lh.ID, plan)
	if err != nil {
		return err
	}
	return warehouse.LoadTable(store.Attribution{}, a.Store, lh.WorkspaceID, lh.ID, name, plan.mode, files, plan.opts)
}

// loadSources reads the file, or the folder's files of the wanted extension, in
// path order. Shortcuts under Files are not followed.
func (a *API) loadSources(itemID string, plan loadPlan) ([]warehouse.LoadFile, error) {
	refuse := func(format string, args ...any) ([]warehouse.LoadFile, error) {
		return nil, &warehouse.DataError{Reason: fmt.Sprintf(format, args...)}
	}
	if !plan.folder {
		f, err := a.Store.GetOneLakePath(itemID, plan.relativePath)
		if errors.Is(err, store.ErrNotFound) {
			return refuse("there is no file at %s", plan.relativePath)
		}
		if err != nil {
			return nil, err
		}
		if f.IsDir {
			return refuse("%s is a folder, and pathType is File", plan.relativePath)
		}
		return []warehouse.LoadFile{{Path: f.RelPath, Content: f.Content}}, nil
	}
	entries, err := a.Store.ListOneLakePaths(itemID, plan.relativePath, plan.recursive)
	if err != nil {
		return nil, err
	}
	var files []warehouse.LoadFile
	for _, e := range entries {
		if e.IsDir || !strings.EqualFold(strings.TrimPrefix(path.Ext(e.RelPath), "."), plan.extension) {
			continue
		}
		files = append(files, warehouse.LoadFile{Path: e.RelPath, Content: e.Content})
	}
	if len(files) == 0 {
		return refuse("there is no .%s file in %s", plan.extension, plan.relativePath)
	}
	return files, nil
}
