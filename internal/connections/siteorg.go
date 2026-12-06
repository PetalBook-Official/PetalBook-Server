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
	// ListTaggedRepos lists the repositories of the plan's organisation that the
	// installation reaches and that carry the topic, with their description.
	ListTaggedRepos(ctx context.Context, p *Plan, topic string) ([]TaggedRepo, error)
	// ReadRepoFile reads one file of a repository's default branch: nil with no
	// error when there is none.
	ReadRepoFile(ctx context.Context, p *Plan, repo *Repo, path string) ([]byte, error)
}

// TaggedRepo is a repository listed by its topic.
type TaggedRepo struct {
	Repo
	Description string
}
