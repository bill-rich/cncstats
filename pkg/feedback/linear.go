package feedback

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
)

// IssueState is a Linear workflow state.
type IssueState struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

// Issue is the subset of a Linear issue we use.
type Issue struct {
	ID         string     `json:"id"`
	Identifier string     `json:"identifier"`
	Title      string     `json:"title"`
	CreatedAt  string     `json:"createdAt"`
	State      IssueState `json:"state"`
}

type linearClient struct {
	cfg  Config
	http *http.Client
}

func newLinearClient(cfg Config) *linearClient {
	return &linearClient{cfg: cfg, http: &http.Client{Timeout: 10 * time.Second}}
}

const issueFields = "id identifier title createdAt state { name type }"

const createMutation = `mutation IssueCreate($input: IssueCreateInput!) {
  issueCreate(input: $input) { success issue { ` + issueFields + ` } }
}`

const issuesQuery = `query Issues($ids: [ID!]) {
  issues(filter: {id: {in: $ids}}, first: 100) { nodes { ` + issueFields + ` } }
}`

func (l *linearClient) do(ctx context.Context, query string, vars map[string]interface{}, out interface{}) error {
	body, err := json.Marshal(map[string]interface{}{"query": query, "variables": vars})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, l.cfg.LinearAPIURL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", l.cfg.LinearAPIKey)
	resp, err := l.http.Do(req)
	if err != nil {
		return errors.New("linear request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("linear returned status %d", resp.StatusCode)
	}
	var env struct {
		Data   json.RawMessage `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&env); err != nil {
		return errors.New("linear response unreadable")
	}
	if len(env.Errors) > 0 {
		return fmt.Errorf("linear returned %d graphql error(s): %s", len(env.Errors), env.Errors[0].Message)
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(env.Data, out); err != nil {
		return errors.New("linear data unreadable")
	}
	return nil
}

// CreateIssue creates an issue in the configured team and outside requests
// state. It never omits the state ID.
func (l *linearClient) CreateIssue(ctx context.Context, title, description string) (Issue, error) {
	if l.cfg.LinearStateID == "" || l.cfg.LinearTeamID == "" {
		return Issue{}, errors.New("linear team or state id not configured")
	}
	input := map[string]interface{}{
		"teamId":      l.cfg.LinearTeamID,
		"stateId":     l.cfg.LinearStateID,
		"title":       title,
		"description": description,
	}
	if l.cfg.LinearLabelID != "" {
		input["labelIds"] = []string{l.cfg.LinearLabelID}
	}
	var out struct {
		IssueCreate struct {
			Success bool  `json:"success"`
			Issue   Issue `json:"issue"`
		} `json:"issueCreate"`
	}
	if err := l.do(ctx, createMutation, map[string]interface{}{"input": input}, &out); err != nil {
		return Issue{}, err
	}
	if !out.IssueCreate.Success {
		return Issue{}, errors.New("linear issueCreate was not successful")
	}
	if out.IssueCreate.Issue.ID == "" || out.IssueCreate.Issue.Identifier == "" {
		return Issue{}, errors.New("linear issueCreate returned no issue")
	}
	return out.IssueCreate.Issue, nil
}

// Issues fetches the given issues. With no ids it makes no request.
func (l *linearClient) Issues(ctx context.Context, ids []string) ([]Issue, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	var out struct {
		Issues struct {
			Nodes []Issue `json:"nodes"`
		} `json:"issues"`
	}
	if err := l.do(ctx, issuesQuery, map[string]interface{}{"ids": ids}, &out); err != nil {
		return nil, err
	}
	return out.Issues.Nodes, nil
}
