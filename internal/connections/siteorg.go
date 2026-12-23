package connections

import "context"

// SiteOrg is what a provider offers for the site's storage organisation (3.6,
// docs/api.md "The site's storage organisation"), the one place the server
// manages the repositories of: it deletes what a purged space had there, reads
// what they weigh and lists them to rebuild spaces from. Every call is made
// through the plan's installation and is held to the plan's owner (the
// organisation): a repository of anyone else's is refused whatever its id.
type SiteOrg interface {
	// DeleteOrgRepo deletes the repository the id names, found by id and not by
	// the name it was made with (a renamed repository is the same one), and only
	// when it is in the plan's organisation. A repository that is not there any
	// more is deleted already: no error.
	DeleteOrgRepo(ctx context.Context, p *Plan, repo *Repo) error
	// OrgRepoBytes is the size the platform reports for the repository, by id,
	// in bytes (it is never downloaded).
	OrgRepoBytes(ctx context.Context, p *Plan, repo *Repo) (int64, error)
	// ListOrgRepos lists the repositories of the plan's organisation that the
	// installation reaches, with their description.
	ListOrgRepos(ctx context.Context, p *Plan) ([]ListedRepo, error)
	// ReadRepoFile reads one file of a repository's default branch: nil with no
	// error when the repository is there and has no such file, and only then.
	ReadRepoFile(ctx context.Context, p *Plan, repo *Repo, path string) ([]byte, error)
}

// ListedRepo is a repository of the organisation as listed.
type ListedRepo struct {
	Repo
	Description string
	// Fork: it was made from another repository, whose description it took.
	Fork bool
}
