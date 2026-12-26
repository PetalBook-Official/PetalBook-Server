package auth

import (
	"context"
	"errors"

	"petalbook.app/server/internal/moderation"
)

// The fields of a refused name, as the answer calls them (Core's docs/api.md, "Names").
const (
	FieldName     = "name"
	FieldUsername = "username"
	FieldOrgName  = "organizationName"
	FieldOrgSlug  = "organizationSlug"
)

// chosenName is a name a person chose, and the one it takes the place of: what does not differ is not looked at.
type chosenName struct{ field, value, was string }

// checkNames refuses (*moderation.Refused) a name that the site's words do not allow. Names of people and of
// organizations follow the site's words, whichever organization they are in.
func (s *Service) checkNames(ctx context.Context, names ...chosenName) error {
	var texts []moderation.Text
	for _, n := range names {
		if n.value != "" && moderation.Normal(n.value) != moderation.Normal(n.was) {
			texts = append(texts, moderation.Text{Field: n.field, Value: n.value})
		}
	}
	if len(texts) == 0 {
		return nil
	}
	rules, err := moderation.FilterOf(s.st).RulesOf(ctx, "")
	if err != nil {
		return err
	}
	return rules.Check(texts...).Refuse()
}

// CheckOrgName is checkNames for an organization's new name, given by its own administrator.
func (s *Service) CheckOrgName(ctx context.Context, name, was string) error {
	return s.checkNames(ctx, chosenName{FieldOrgName, name, was})
}

// usernameSource is what a username is made from: the account's name, or nothing when the words refuse the name or what
// would be made of it. It never fails an account: without the rules the name is taken.
func (s *Service) usernameSource(ctx context.Context, name string) string {
	err := s.checkNames(ctx, chosenName{field: FieldName, value: name}, chosenName{field: FieldUsername, value: usernameStem(name)})
	if refused := (*moderation.Refused)(nil); errors.As(err, &refused) {
		return ""
	}
	if err != nil {
		s.log.Warn("could not check a name", "error", err)
	}
	return name
}
