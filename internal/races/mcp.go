package races

import (
	"context"
	"errors"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func NewMCP(s *Service) *mcp.Server {
	server := mcp.NewServer(&mcp.Implementation{Name: "race-mcp", Version: "0.1.0"}, &mcp.ServerOptions{Instructions: "Race data is partial and may change. Always report source_url, fetched_at and coverage warnings. Upcoming is not a confirmed registration opening. Never invent fees, deadlines or official registration URLs."})
	read := &mcp.ToolAnnotations{ReadOnlyHint: true, IdempotentHint: true, OpenWorldHint: boolPtr(true)}
	mcp.AddTool(server, &mcp.Tool{Name: "search_races", Description: "Search public race calendar and open registrations by region, distance, confirmed date and source registration status. Partial Mainland China coverage; Hong Kong, Macau and short races are not guaranteed.", Annotations: read}, func(ctx context.Context, _ *mcp.CallToolRequest, f Filter) (*mcp.CallToolResult, SearchResult, error) {
		r, e := s.Search(ctx, f)
		return nil, r, e
	})
	type getInput struct {
		ID string `json:"id" jsonschema:"Namespaced race id, for example calendar:322"`
	}
	type detail struct {
		Race     Race     `json:"race"`
		Coverage Coverage `json:"coverage"`
	}
	mcp.AddTool(server, &mcp.Tool{Name: "get_race", Description: "Read publicly exposed race details. Exact registration dates, fees and official entry links may be unavailable.", Annotations: read}, func(ctx context.Context, _ *mcp.CallToolRequest, input getInput) (*mcp.CallToolResult, detail, error) {
		r, e := s.Get(ctx, input.ID)
		return nil, detail{r, CalendarCoverage}, e
	})
	type changesInput struct {
		AfterID uint64 `json:"after_id,omitempty" jsonschema:"Exclusive cursor from a previous response, default 0"`
		Limit   int    `json:"limit,omitempty" jsonschema:"Default 50, maximum 200"`
	}
	type changesResult struct {
		Changes        []Change `json:"changes"`
		NextAfterID    uint64   `json:"next_after_id"`
		RetentionDays  int      `json:"retention_days"`
		Coverage       Coverage `json:"coverage"`
		Note           string   `json:"note"`
		RefreshWarning string   `json:"refresh_warning,omitempty"`
	}
	mcp.AddTool(server, &mcp.Tool{Name: "list_registration_changes", Description: "Poll durable observed registration changes using an after_id cursor. Requires PostgreSQL. First successful calendar fetch establishes a silent baseline. No webhook delivery.", Annotations: read}, func(ctx context.Context, _ *mcp.CallToolRequest, input changesInput) (*mcp.CallToolResult, changesResult, error) {
		if s.DB == nil {
			return nil, changesResult{}, errors.New("registration history requires DATABASE_URL")
		}
		if input.Limit < 0 || input.Limit > 200 {
			return nil, changesResult{}, errors.New("limit must be 0..200")
		}
		_, refreshErr := s.load(ctx, "list")
		rows, err := Changes(ctx, s.DB, input.AfterID, input.Limit)
		next := input.AfterID
		if len(rows) > 0 {
			next = rows[len(rows)-1].ID
		}
		result := changesResult{Changes: rows, NextAfterID: next, RetentionDays: 30, Coverage: CalendarCoverage, Note: "Observed changes only. No event is inferred from a race disappearing. Polling can miss intermediate transitions; no complete multi-year or real-time guarantee."}
		if refreshErr != nil {
			result.RefreshWarning = refreshErr.Error()
		}
		return nil, result, err
	})
	return server
}
func boolPtr(v bool) *bool { return &v }
