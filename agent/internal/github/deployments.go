package github

import (
	"context"
	"errors"
	"net/http"
	"strconv"
)

// StatusContext is the commit status context for an app. One context per app
// covers build and deploy, so two apps on one repo do not overwrite each other.
func StatusContext(appSlug string) string { return "modulo/" + appSlug }

// DeploymentRequest is the body for creating a GitHub Deployment.
type DeploymentRequest struct {
	Ref                   string   `json:"ref"`
	Environment           string   `json:"environment"`
	Description           string   `json:"description"`
	AutoMerge             bool     `json:"auto_merge"`
	RequiredContexts      []string `json:"required_contexts"`
	TransientEnvironment  bool     `json:"transient_environment"`
	ProductionEnvironment bool     `json:"production_environment"`
}

// NewProductionDeployment is the request Modulo sends: production, no auto
// merge, no required status contexts (the build status is not a gate).
func NewProductionDeployment(ref, description string) DeploymentRequest {
	return DeploymentRequest{
		Ref: ref, Environment: "production", Description: description,
		RequiredContexts:      []string{},
		ProductionEnvironment: true,
	}
}

// CreateDeployment creates a GitHub Deployment and returns its id.
func (c *Client) CreateDeployment(ctx context.Context, tok Token, fullName string, req DeploymentRequest) (int64, error) {
	var out struct {
		ID int64 `json:"id"`
	}
	if err := c.do(ctx, http.MethodPost, "/repos/"+fullName+"/deployments", tok.Value(), req, &out); err != nil {
		return 0, err
	}
	if out.ID == 0 {
		return 0, errors.New("github returned no deployment id")
	}
	return out.ID, nil
}

// DeploymentStatus is one status of a GitHub Deployment.
type DeploymentStatus struct {
	State          string `json:"state"` // in_progress, success, failure, inactive
	Description    string `json:"description"`
	EnvironmentURL string `json:"environment_url,omitempty"`
	LogURL         string `json:"log_url,omitempty"`
	Environment    string `json:"environment"`
}

// CreateDeploymentStatus sets a status on a GitHub Deployment.
func (c *Client) CreateDeploymentStatus(ctx context.Context, tok Token, fullName string, deploymentID int64, st DeploymentStatus) error {
	if st.Environment == "" {
		st.Environment = "production"
	}
	path := "/repos/" + fullName + "/deployments/" + strconv.FormatInt(deploymentID, 10) + "/statuses"
	return c.do(ctx, http.MethodPost, path, tok.Value(), st, nil)
}
