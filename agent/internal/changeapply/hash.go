package changeapply

import "github.com/ashis05/modulo/agent/internal/configplan"

// RequestHash is the plan hash of a build, redeploy or rollback request. It is
// configplan.AppRequestHash (one implementation, one shared test vector in
// contracts/testdata/change_request_hash.json).
func RequestHash(kind, projectID, appID, commitSHA, sourceDeploymentID string) string {
	return configplan.AppRequestHash(kind, projectID, appID, commitSHA, sourceDeploymentID)
}
