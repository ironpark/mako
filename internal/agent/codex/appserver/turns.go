package appserver

import (
	"cmp"
	"context"
	"errors"
	"slices"
)

// turnPageSize is how many turns one thread/turns/list asks for; the server
// may give fewer.
const turnPageSize = 200

type threadTurnsListParams struct {
	ThreadID      string `json:"threadId"`
	Cursor        string `json:"cursor,omitempty"`
	Limit         int    `json:"limit"`
	SortDirection string `json:"sortDirection"` // "asc" or "desc"
	ItemsView     string `json:"itemsView"`
}

type threadTurnsListResult struct {
	Data       []ThreadTurnSummary `json:"data"`
	NextCursor string              `json:"nextCursor"`
}

// listTurns gives one page of a thread's turns without their items. A long
// thread with them, which thread/read gives in one piece, can go over what a
// connection takes for a message, and that ends the connection.
func (c *AppServerClient) listTurns(ctx context.Context, p threadTurnsListParams) (threadTurnsListResult, error) {
	p.ItemsView = "notLoaded"
	var res threadTurnsListResult
	err := c.Call(ctx, "thread/turns/list", p, &res)
	if !IsMethodNotFound(err) {
		return res, err
	}
	// A Codex from before thread/turns/list.
	read, err := c.ThreadRead(ctx, p.ThreadID, true)
	res.Data = read.Thread.Turns
	if p.SortDirection == "desc" {
		slices.Reverse(res.Data)
	}
	return res, err
}

// ThreadTurns lists every turn of a thread, the oldest first.
func (c *AppServerClient) ThreadTurns(ctx context.Context, threadID string) ([]ThreadTurnSummary, error) {
	var turns []ThreadTurnSummary
	p := threadTurnsListParams{ThreadID: threadID, Limit: turnPageSize, SortDirection: "asc"}
	for {
		page, err := c.listTurns(ctx, p)
		if err != nil {
			return nil, err
		}
		turns = append(turns, page.Data...)
		if page.NextCursor == "" {
			return turns, nil
		}
		if page.NextCursor == p.Cursor {
			return nil, errors.New("codex app-server: thread/turns/list does not advance")
		}
		p.Cursor = page.NextCursor
	}
}

// ActiveTurn returns the id of the turn a thread is in, or "" when it is in
// none. Only the newest turns are looked at.
func (c *AppServerClient) ActiveTurn(ctx context.Context, threadID string) (string, error) {
	page, err := c.listTurns(ctx, threadTurnsListParams{ThreadID: threadID, Limit: 10, SortDirection: "desc"})
	for _, turn := range page.Data {
		if turn.ID != "" && cmp.Or(turn.Status, "inProgress") == "inProgress" {
			return turn.ID, nil
		}
	}
	return "", err
}
