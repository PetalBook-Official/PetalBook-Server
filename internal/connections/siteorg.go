package connections

import "context"

// SiteOrg is what a provider offers for the site's storage organisation (3.6,
// docs/api.md "The site's storage organisation"), the one place the server
// manages the repositories of: it deletes or empties what a purged space had
// there, reads what they weigh and lists them to rebuild spaces from. Every call is made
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
	// OrgAccount is the id and the login of the account the plan's installation
	// is on now: the login changes when the organisation is renamed.
	OrgAccount(ctx context.Context, p *Plan) (id int64, login string, err error)
	// ListOrgRepos lists the repositories of the plan's organisation that the
	// installation reaches, with their description.
	ListOrgRepos(ctx context.Context, p *Plan) ([]ListedRepo, error)
	// ReadRepoFile reads one file of a repository's default branch: nil with no
	// error when the repository is there and has no such file, and only then.
	ReadRepoFile(ctx context.Context, p *Plan, repo *Repo, path string) ([]byte, error)
	RepoLooker
	// OrgRepoHead says what the repository's default branch is on, by id.
	OrgRepoHead(ctx context.Context, p *Plan, repo *Repo) (*RepoHead, error)
	// EmptyOrgRepo takes the content of the repository the id names away, for an
	// installation that may not delete it: every other branch and every tag is
	// deleted, and then, when none of them is left, the default branch is put on
	// one commit without a file or a history that says message. It cannot be
	// undone: the caller has made sure which repository it is. The credential it
	// uses is for that repository alone. A branch or tag the platform refuses to
	// change is an error with the code CodeRefRefused.
	EmptyOrgRepo(ctx context.Context, p *Plan, repo *Repo, message string) error
}

// CodeRefRefused: the platform refused to change a branch or a tag (it is
// protected).
const CodeRefRefused = "ref_refused"

// RepoHead is what a repository's default branch is on.
type RepoHead struct {
	// None: the repository has no commit.
	None bool
	// Blank: the commit has no file and nothing before it; Message is what it says.
	Blank   bool
	Message string
	// Others: there are branches or tags beside it.
	Others bool
}

// ListedRepo is a repository of the organisation as listed.
type ListedRepo struct {
	Repo
	Description string
	// Fork: it was made from another repository, whose description it took.
	Fork bool
}
