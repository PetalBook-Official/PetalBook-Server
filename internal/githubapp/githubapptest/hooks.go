package githubapptest

import "net/http"

// serveHook is GitHub's answer to a repository webhook made with a token of the
// App: a person's user-to-server token has only the App's permissions, which do
// not include "Repository webhooks", so it is refused 403 "Resource not
// accessible by integration" whatever the person may do on the repository by
// hand; so is an installation's token. Counted in HookAttempts.
func (f *Fake) serveHook(w http.ResponseWriter, _ *http.Request, _ principal, _ []string) {
	f.mu.Lock()
	f.hookTries++
	f.mu.Unlock()
	apiError(w, 403, "Resource not accessible by integration")
}

// HookAttempts is how many times a token of the App tried to make or delete a
// repository webhook.
func (f *Fake) HookAttempts() int { f.mu.Lock(); defer f.mu.Unlock(); return f.hookTries }
