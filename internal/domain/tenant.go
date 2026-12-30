package domain

import (
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	maxName  = 100
	maxLimit = 1_000_000_000
)

// An Organization has teams, a team has projects and a project has keys.
// Limits, keys and records belong to exactly one project.
type Organization struct {
	ID, Name string
	Created  time.Time
}

type Team struct {
	ID, OrganizationID, Name string
	Created                  time.Time
}

type Project struct {
	ID, TeamID, Name string
	Limits           Limits
	Created          time.Time
}

// Limits apply to all of a project's requests together, on every replica.
type Limits struct {
	RequestsPerMinute, TokensPerMinute, ConcurrentRequests int
}

// Validate requires every limit, so that none is left open by accident.
func (l Limits) Validate() error {
	for _, n := range []int{l.RequestsPerMinute, l.TokensPerMinute, l.ConcurrentRequests} {
		if n < 1 || n > maxLimit {
			return ErrLimits
		}
	}
	return nil
}

// ValidateName checks the name of an organization, team, project or key.
func ValidateName(name string) error {
	if name == "" || utf8.RuneCountInString(name) > maxName || strings.TrimSpace(name) != name || strings.ContainsFunc(name, unicode.IsControl) {
		return ErrName
	}
	return nil
}

// Key describes a project key without its secret.
type Key struct {
	ID, ProjectID, Name string
	// Prefix is the start of the secret, to recognize it by.
	Prefix  string
	Created time.Time
	Revoked *time.Time
}

// Caller is the project and key that a request was authenticated with.
type Caller struct {
	ProjectID, KeyID string
	Limits           Limits
}
