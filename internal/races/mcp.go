package races

import (
	"context"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func NewMCP(s *Service) *mcp.Server {
	server := mcp.NewServer(&mcp.Implementation{Name: "race-mcp", Version: "0.1.0"}, &mcp.ServerOptions{Instructions: "Use search_races to discover races by date and get_race to revisit a known ID. The client owns watched races, prior observations, comparisons and notifications; this server does not store race history or monitor registrations. Always report source_url, fetched_at and coverage warnings. Upcoming is not a confirmed registration opening. Never invent fees, deadlines, shuttle information, organizer announcements or official registration URLs."})
	read := &mcp.ToolAnnotations{ReadOnlyHint: true, IdempotentHint: true, OpenWorldHint: boolPtr(true)}
	mcp.AddTool(server, &mcp.Tool{Name: "search_races", Description: "Discover races using the calendar's filters: year, months, province/region, A/B/C category, full/half distance and source status (upcoming, open, closed, racing, ended). Also supports keyword, confirmed date range, sorting and pagination. Fetches requested annual calendars; date ranges may span at most three years. Current observations are not a newly published feed; compare stable IDs with your own memory to identify new matches. Partial Mainland China coverage; Hong Kong, Macau and short races are not guaranteed.", Annotations: read}, func(ctx context.Context, _ *mcp.CallToolRequest, f Filter) (*mcp.CallToolResult, SearchResult, error) {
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
	mcp.AddTool(server, &mcp.Tool{Name: "get_race", Description: "Read the latest cached public observation for a known race ID, including confirmed race date, start time and source status. Revisit and compare fields with your own previous observation to monitor changes. Shuttle arrangements and organizer announcements are not currently provided; exact registration dates, fees and official entry links may also be unavailable.", Annotations: read}, func(ctx context.Context, _ *mcp.CallToolRequest, input getInput) (*mcp.CallToolResult, detail, error) {
		r, e := s.Get(ctx, input.ID)
		return nil, detail{r, CalendarCoverage}, e
	})
	return server
}
func boolPtr(v bool) *bool { return &v }
