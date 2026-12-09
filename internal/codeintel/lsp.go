package codeintel

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"
)

// The subset of LSP 3.17 types this client sends and decodes. Union-typed
// fields are kept as json.RawMessage and decoded on demand.

type lspPosition struct {
	Line      int `json:"line"`
	Character int `json:"character"`
}

type lspRange struct {
	Start lspPosition `json:"start"`
	End   lspPosition `json:"end"`
}

type lspLocation struct {
	URI   string   `json:"uri"`
	Range lspRange `json:"range"`
}

type lspLocationLink struct {
	TargetURI            string   `json:"targetUri"`
	TargetRange          lspRange `json:"targetRange"`
	TargetSelectionRange lspRange `json:"targetSelectionRange"`
}

type textDocumentIdentifier struct {
	URI string `json:"uri"`
}

type textDocumentItem struct {
	URI        string `json:"uri"`
	LanguageID string `json:"languageId"`
	Version    int32  `json:"version"`
	Text       string `json:"text"`
}

type versionedTextDocumentIdentifier struct {
	URI     string `json:"uri"`
	Version int32  `json:"version"`
}

type textDocumentPositionParams struct {
	TextDocument textDocumentIdentifier `json:"textDocument"`
	Position     lspPosition            `json:"position"`
}

type referenceParams struct {
	TextDocument textDocumentIdentifier `json:"textDocument"`
	Position     lspPosition            `json:"position"`
	Context      struct {
		IncludeDeclaration bool `json:"includeDeclaration"`
	} `json:"context"`
}

type renameParams struct {
	TextDocument textDocumentIdentifier `json:"textDocument"`
	Position     lspPosition            `json:"position"`
	NewName      string                 `json:"newName"`
}

type textDocumentContentChangeEvent struct {
	Range *lspRange `json:"range,omitempty"`
	Text  string    `json:"text"`
}

type didChangeParams struct {
	TextDocument   versionedTextDocumentIdentifier  `json:"textDocument"`
	ContentChanges []textDocumentContentChangeEvent `json:"contentChanges"`
}

type fileEvent struct {
	URI  string `json:"uri"`
	Type int    `json:"type"` // 1 created, 2 changed, 3 deleted
}

const (
	fileCreated = 1
	fileChanged = 2
	fileDeleted = 3
)

type documentSymbol struct {
	Name           string           `json:"name"`
	Detail         string           `json:"detail"`
	Kind           int              `json:"kind"`
	Range          lspRange         `json:"range"`
	SelectionRange lspRange         `json:"selectionRange"`
	Children       []documentSymbol `json:"children"`
}

type symbolInformation struct {
	Name          string          `json:"name"`
	Kind          int             `json:"kind"`
	ContainerName string          `json:"containerName"`
	Location      json.RawMessage `json:"location"` // Location, or {uri} for WorkspaceSymbol
}

type lspDiagnostic struct {
	Range    lspRange        `json:"range"`
	Severity int             `json:"severity"`
	Code     json.RawMessage `json:"code,omitempty"`
	Source   string          `json:"source"`
	Message  string          `json:"message"`
}

type publishDiagnosticsParams struct {
	URI         string          `json:"uri"`
	Version     *int32          `json:"version"`
	Diagnostics []lspDiagnostic `json:"diagnostics"`
}

type documentDiagnosticReport struct {
	Kind  string          `json:"kind"` // full | unchanged
	Items []lspDiagnostic `json:"items"`
}

type textEdit struct {
	Range   lspRange `json:"range"`
	NewText string   `json:"newText"`
}

type workspaceEdit struct {
	Changes         map[string][]textEdit `json:"changes"`
	DocumentChanges []json.RawMessage     `json:"documentChanges"`
}

type initializeResult struct {
	Capabilities serverCapabilities `json:"capabilities"`
	ServerInfo   *struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	} `json:"serverInfo"`
}

type serverCapabilities struct {
	PositionEncoding        string          `json:"positionEncoding"`
	TextDocumentSync        json.RawMessage `json:"textDocumentSync"`
	DocumentSymbolProvider  json.RawMessage `json:"documentSymbolProvider"`
	DefinitionProvider      json.RawMessage `json:"definitionProvider"`
	ReferencesProvider      json.RawMessage `json:"referencesProvider"`
	RenameProvider          json.RawMessage `json:"renameProvider"`
	WorkspaceSymbolProvider json.RawMessage `json:"workspaceSymbolProvider"`
	DiagnosticProvider      json.RawMessage `json:"diagnosticProvider"`
}

// syncKind values of TextDocumentSyncKind.
const (
	syncNone        = 0
	syncFull        = 1
	syncIncremental = 2
)

// syncOptions is the decoded textDocumentSync capability.
type syncOptions struct {
	openClose bool
	change    int
	save      bool
	saveText  bool
}

func decodeSync(raw json.RawMessage) syncOptions {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return syncOptions{}
	}
	if raw[0] != '{' {
		n, err := strconv.Atoi(string(raw))
		if err != nil {
			return syncOptions{}
		}
		// The numeric form implies open/close notifications.
		return syncOptions{openClose: n != syncNone, change: n}
	}
	var o struct {
		OpenClose bool            `json:"openClose"`
		Change    int             `json:"change"`
		Save      json.RawMessage `json:"save"`
	}
	if err := json.Unmarshal(raw, &o); err != nil {
		return syncOptions{}
	}
	s := syncOptions{openClose: o.OpenClose, change: o.Change}
	save := bytes.TrimSpace(o.Save)
	switch {
	case len(save) == 0 || string(save) == "null" || string(save) == "false":
	case string(save) == "true":
		s.save = true
	default:
		var so struct {
			IncludeText bool `json:"includeText"`
		}
		if json.Unmarshal(save, &so) == nil {
			s.save, s.saveText = true, so.IncludeText
		}
	}
	return s
}

// capEnabled reports a `boolean | Options` capability as enabled.
func capEnabled(raw json.RawMessage) bool {
	raw = bytes.TrimSpace(raw)
	return len(raw) > 0 && string(raw) != "null" && string(raw) != "false"
}

// renamePrepare reports renameProvider.prepareProvider.
func renamePrepare(raw json.RawMessage) bool {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '{' {
		return false
	}
	var o struct {
		PrepareProvider bool `json:"prepareProvider"`
	}
	return json.Unmarshal(raw, &o) == nil && o.PrepareProvider
}

// symbolKindName maps an LSP SymbolKind to the lowercase name used in Symbol.Kind.
func symbolKindName(k int) string {
	names := [...]string{"", "file", "module", "namespace", "package", "class", "method", "property",
		"field", "constructor", "enum", "interface", "function", "variable", "constant", "string",
		"number", "boolean", "array", "object", "key", "null", "enumMember", "struct", "event",
		"operator", "typeParameter"}
	if k > 0 && k < len(names) {
		return names[k]
	}
	return "unknown"
}

// severityName maps an LSP DiagnosticSeverity.
func severityName(s int) string {
	switch s {
	case 1:
		return "error"
	case 2:
		return "warning"
	case 3:
		return "information"
	case 4:
		return "hint"
	default:
		return "error" // LSP: a missing severity is interpreted by the client; errors are the safe reading
	}
}

// diagCode renders an `integer | string` diagnostic code.
func diagCode(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	if raw[0] == '"' {
		var s string
		if json.Unmarshal(raw, &s) == nil {
			return s
		}
	}
	return strings.Trim(string(raw), `"`)
}

// clientCapabilities is what agy-x announces in initialize.
func clientCapabilities() map[string]any {
	kinds := make([]int, 26)
	for i := range kinds {
		kinds[i] = i + 1
	}
	return map[string]any{
		"general": map[string]any{
			"positionEncodings": []string{"utf-8", "utf-16"},
		},
		"workspace": map[string]any{
			"applyEdit":              false,
			"configuration":          true,
			"workspaceFolders":       true,
			"didChangeWatchedFiles":  map[string]any{"dynamicRegistration": true, "relativePatternSupport": false},
			"didChangeConfiguration": map[string]any{"dynamicRegistration": false},
			"symbol": map[string]any{
				"dynamicRegistration": false,
				"symbolKind":          map[string]any{"valueSet": kinds},
			},
			"workspaceEdit": map[string]any{
				"documentChanges":    true,
				"resourceOperations": []string{"create", "rename", "delete"},
				"failureHandling":    "abort",
			},
			"diagnostics": map[string]any{"refreshSupport": true},
		},
		"textDocument": map[string]any{
			"synchronization": map[string]any{
				"dynamicRegistration": false,
				"willSave":            false,
				"willSaveWaitUntil":   false,
				"didSave":             true,
			},
			"documentSymbol": map[string]any{
				"dynamicRegistration":               false,
				"hierarchicalDocumentSymbolSupport": true,
				"symbolKind":                        map[string]any{"valueSet": kinds},
			},
			"definition": map[string]any{"dynamicRegistration": false, "linkSupport": true},
			"references": map[string]any{"dynamicRegistration": false},
			"rename": map[string]any{
				"dynamicRegistration":           false,
				"prepareSupport":                true,
				"honorsChangeAnnotations":       false,
				"prepareSupportDefaultBehavior": 1,
			},
			"publishDiagnostics": map[string]any{
				"relatedInformation":     false,
				"versionSupport":         true,
				"codeDescriptionSupport": false,
				"dataSupport":            false,
			},
			"diagnostic": map[string]any{"dynamicRegistration": false, "relatedDocumentSupport": false},
		},
		"window": map[string]any{
			"workDoneProgress": true,
			"showMessage":      map[string]any{},
			"showDocument":     map[string]any{"support": false},
		},
		"experimental": map[string]any{
			// rust-analyzer: report quiescence so requests wait for indexing.
			"serverStatusNotification": true,
		},
	}
}
