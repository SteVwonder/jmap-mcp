package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"

	"github.com/SteVwonder/jmap-mcp/internal/jmap"
)

// MailService defines the folder-scoped read-only JMAP operations exposed as MCP tools.
type MailService interface {
	ListFolders(ctx context.Context) ([]jmap.FolderSummary, error)
	SearchEmails(ctx context.Context, params jmap.SearchParams) (*jmap.SearchResult, error)
	ReadEmail(ctx context.Context, params jmap.ReadEmailParams) (*jmap.EmailDetail, error)
	ReadThread(ctx context.Context, params jmap.ReadThreadParams) (*jmap.ThreadDetail, error)
	ReadAttachment(ctx context.Context, params jmap.ReadAttachmentParams) (*jmap.AttachmentContent, error)
}

// ArchiveMailService defines the opt-in archive-only operation exposed when archival is enabled.
type ArchiveMailService interface {
	ArchiveEmail(ctx context.Context, params jmap.ArchiveEmailParams) (*jmap.ArchiveResult, error)
}

func readOnlyAnnotations(title string) *ToolAnnotations {
	return &ToolAnnotations{
		Title:           title,
		ReadOnlyHint:    boolPtr(true),
		DestructiveHint: boolPtr(false),
		IdempotentHint:  boolPtr(true),
		OpenWorldHint:   boolPtr(false),
	}
}

// RegisterMailTools registers the five read-only, folder-scoped email tools on srv.
func RegisterMailTools(srv *Server, mail MailService) {
	srv.RegisterTool(Tool{
		Name:        "list_folders",
		Description: "List the email folders explicitly permitted by this server's allowlist, including message and unread counts.",
		InputSchema: map[string]any{
			"type":                 "object",
			"properties":           map[string]any{},
			"additionalProperties": false,
		},
		Annotations: readOnlyAnnotations("List Allowed Folders"),
	}, func(ctx context.Context, rawArgs json.RawMessage) (*CallToolResult, error) {
		var args struct{}
		if err := decodeStrictArgs(rawArgs, &args); err != nil {
			return nil, InvalidParamsError{Err: err}
		}
		folders, err := mail.ListFolders(ctx)
		if err != nil {
			return nil, err
		}
		return jsonToolResult(map[string]any{"folders": folders})
	})

	srv.RegisterTool(Tool{
		Name:        "search_email",
		Description: "Search emails strictly within the allowed folders. Supports filtering by folder path, text query, sender, recipients, subject, body, attachment presence, unread state, and RFC 3339 date bounds.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"folder": map[string]any{
					"type":        "string",
					"description": "Optional exact folder path from list_folders to narrow the search to a single allowed folder.",
				},
				"query": map[string]any{
					"type":        "string",
					"description": "Full-text search across subject, sender, recipients, and body.",
				},
				"from": map[string]any{
					"type":        "string",
					"description": "Filter by sender name or email address.",
				},
				"to": map[string]any{
					"type":        "string",
					"description": "Filter by To recipient name or email address.",
				},
				"cc": map[string]any{
					"type":        "string",
					"description": "Filter by CC recipient name or email address.",
				},
				"subject": map[string]any{
					"type":        "string",
					"description": "Filter by text in the email subject.",
				},
				"body": map[string]any{
					"type":        "string",
					"description": "Filter by text in the email body.",
				},
				"has_attachment": map[string]any{
					"type":        "boolean",
					"description": "Filter for emails with (true) or without (false) attachments.",
				},
				"unread": map[string]any{
					"type":        "boolean",
					"description": "Filter for unread (true) or read (false) emails.",
				},
				"before": map[string]any{
					"type":        "string",
					"description": "Return emails received before this RFC 3339 timestamp (e.g. 2026-01-31T23:59:59Z).",
				},
				"after": map[string]any{
					"type":        "string",
					"description": "Return emails received at or after this RFC 3339 timestamp (e.g. 2026-01-01T00:00:00Z).",
				},
				"limit": map[string]any{
					"type":        "integer",
					"description": "Maximum number of emails to return (default 20, max 100).",
					"minimum":     1,
					"maximum":     jmap.MaxSearchLimit,
				},
				"offset": map[string]any{
					"type":        "integer",
					"description": "Pagination offset into matching results (default 0).",
					"minimum":     0,
				},
			},
			"additionalProperties": false,
		},
		Annotations: readOnlyAnnotations("Search Emails"),
	}, func(ctx context.Context, rawArgs json.RawMessage) (*CallToolResult, error) {
		var args struct {
			Folder        string `json:"folder"`
			Query         string `json:"query"`
			From          string `json:"from"`
			To            string `json:"to"`
			CC            string `json:"cc"`
			Subject       string `json:"subject"`
			Body          string `json:"body"`
			HasAttachment *bool  `json:"has_attachment"`
			Unread        *bool  `json:"unread"`
			Before        string `json:"before"`
			After         string `json:"after"`
			Limit         int    `json:"limit"`
			Offset        int    `json:"offset"`
		}
		if err := decodeStrictArgs(rawArgs, &args); err != nil {
			return nil, InvalidParamsError{Err: err}
		}
		res, err := mail.SearchEmails(ctx, jmap.SearchParams{
			Folder:        args.Folder,
			Query:         args.Query,
			From:          args.From,
			To:            args.To,
			CC:            args.CC,
			Subject:       args.Subject,
			Body:          args.Body,
			HasAttachment: args.HasAttachment,
			Unread:        args.Unread,
			Before:        args.Before,
			After:         args.After,
			Limit:         args.Limit,
			Offset:        args.Offset,
		})
		if err != nil {
			return nil, err
		}
		return jsonToolResult(res)
	})

	srv.RegisterTool(Tool{
		Name:        "read_email",
		Description: "Read a single email by email_id, including headers, body text, and attachment metadata. Rejected if the email is not in an allowed folder.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"email_id": map[string]any{
					"type":        "string",
					"description": "The JMAP email ID returned by search_email.",
				},
				"include_html": map[string]any{
					"type":        "boolean",
					"description": "Also include the HTML body when a plain-text body is present (default false).",
				},
				"max_body_chars": map[string]any{
					"type":        "integer",
					"description": "Maximum body characters to return before truncating (default 50000, max 200000).",
					"minimum":     1,
					"maximum":     jmap.MaxReadBodyChars,
				},
			},
			"required":             []string{"email_id"},
			"additionalProperties": false,
		},
		Annotations: readOnlyAnnotations("Read Email"),
	}, func(ctx context.Context, rawArgs json.RawMessage) (*CallToolResult, error) {
		var args struct {
			EmailID      string `json:"email_id"`
			IncludeHTML  bool   `json:"include_html"`
			MaxBodyChars int    `json:"max_body_chars"`
		}
		if err := decodeStrictArgs(rawArgs, &args); err != nil {
			return nil, InvalidParamsError{Err: err}
		}
		if args.EmailID == "" {
			return nil, InvalidParamsError{Err: fmt.Errorf("email_id is required")}
		}
		email, err := mail.ReadEmail(ctx, jmap.ReadEmailParams{
			EmailID:      args.EmailID,
			IncludeHTML:  args.IncludeHTML,
			MaxBodyChars: args.MaxBodyChars,
		})
		if err != nil {
			return nil, err
		}
		return jsonToolResult(email)
	})

	srv.RegisterTool(Tool{
		Name:        "read_thread",
		Description: "Read all emails in a thread that belong to allowed folders. Messages in disallowed folders are stripped automatically.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"thread_id": map[string]any{
					"type":        "string",
					"description": "The JMAP thread ID returned by search_email or read_email.",
				},
				"include_html": map[string]any{
					"type":        "boolean",
					"description": "Also include HTML bodies when plain-text bodies are present (default false).",
				},
				"max_body_chars": map[string]any{
					"type":        "integer",
					"description": "Maximum body characters per message before truncating (default 20000, max 100000).",
					"minimum":     1,
					"maximum":     jmap.MaxThreadBodyChars,
				},
			},
			"required":             []string{"thread_id"},
			"additionalProperties": false,
		},
		Annotations: readOnlyAnnotations("Read Thread"),
	}, func(ctx context.Context, rawArgs json.RawMessage) (*CallToolResult, error) {
		var args struct {
			ThreadID     string `json:"thread_id"`
			IncludeHTML  bool   `json:"include_html"`
			MaxBodyChars int    `json:"max_body_chars"`
		}
		if err := decodeStrictArgs(rawArgs, &args); err != nil {
			return nil, InvalidParamsError{Err: err}
		}
		if args.ThreadID == "" {
			return nil, InvalidParamsError{Err: fmt.Errorf("thread_id is required")}
		}
		thread, err := mail.ReadThread(ctx, jmap.ReadThreadParams{
			ThreadID:     args.ThreadID,
			IncludeHTML:  args.IncludeHTML,
			MaxBodyChars: args.MaxBodyChars,
		})
		if err != nil {
			return nil, err
		}
		return jsonToolResult(thread)
	})

	srv.RegisterTool(Tool{
		Name:        "read_attachment",
		Description: "Download an attachment from a verified allowed email. Both email_id and blob_id are required to enforce folder scoping. Text attachments are returned as UTF-8; binary attachments are base64-encoded.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"email_id": map[string]any{
					"type":        "string",
					"description": "The JMAP email ID owning the attachment.",
				},
				"blob_id": map[string]any{
					"type":        "string",
					"description": "The attachment blobId from read_email or read_thread.",
				},
			},
			"required":             []string{"email_id", "blob_id"},
			"additionalProperties": false,
		},
		Annotations: readOnlyAnnotations("Read Attachment"),
	}, func(ctx context.Context, rawArgs json.RawMessage) (*CallToolResult, error) {
		var args struct {
			EmailID string `json:"email_id"`
			BlobID  string `json:"blob_id"`
		}
		if err := decodeStrictArgs(rawArgs, &args); err != nil {
			return nil, InvalidParamsError{Err: err}
		}
		if args.EmailID == "" || args.BlobID == "" {
			return nil, InvalidParamsError{Err: fmt.Errorf("email_id and blob_id are required")}
		}
		att, err := mail.ReadAttachment(ctx, jmap.ReadAttachmentParams{
			EmailID: args.EmailID,
			BlobID:  args.BlobID,
		})
		if err != nil {
			return nil, err
		}
		return jsonToolResult(att)
	})
}

// RegisterArchiveTool registers the opt-in archive_email tool on srv.
// It only permits moving allowlisted emails to the server-configured Archive
// folder and never exposes delete, arbitrary move, or flag modification.
func RegisterArchiveTool(srv *Server, mail ArchiveMailService) {
	srv.RegisterTool(Tool{
		Name:        "archive_email",
		Description: "Archive an email by moving it out of its allowed folder(s) into the server-configured Archive folder. Rejected if the email is not in an allowed folder. Does not delete emails or modify keywords/flags.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"email_id": map[string]any{
					"type":        "string",
					"description": "The JMAP email ID to archive (must belong to an allowed folder).",
				},
			},
			"required":             []string{"email_id"},
			"additionalProperties": false,
		},
		Annotations: &ToolAnnotations{
			Title:           "Archive Email",
			ReadOnlyHint:    boolPtr(false),
			DestructiveHint: boolPtr(false),
			IdempotentHint:  boolPtr(true),
			OpenWorldHint:   boolPtr(false),
		},
	}, func(ctx context.Context, rawArgs json.RawMessage) (*CallToolResult, error) {
		var args struct {
			EmailID string `json:"email_id"`
		}
		if err := decodeStrictArgs(rawArgs, &args); err != nil {
			return nil, InvalidParamsError{Err: err}
		}
		if args.EmailID == "" {
			return nil, InvalidParamsError{Err: fmt.Errorf("email_id is required")}
		}
		res, err := mail.ArchiveEmail(ctx, jmap.ArchiveEmailParams{
			EmailID: args.EmailID,
		})
		if err != nil {
			return nil, err
		}
		return jsonToolResult(res)
	})
}

func decodeStrictArgs(raw json.RawMessage, dst any) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("invalid arguments: %w", err)
	}
	// Ensure there is no trailing JSON content.
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return fmt.Errorf("invalid arguments: unexpected trailing data")
	}
	return nil
}

func jsonToolResult(v any) (*CallToolResult, error) {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("encode tool result: %w", err)
	}
	return &CallToolResult{
		Content: []ContentBlock{{
			Type: "text",
			Text: string(b),
		}},
	}, nil
}
