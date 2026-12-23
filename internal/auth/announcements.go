package auth

import "context"

// What a person has read of the site's announcements is kept with the cached
// copy of their account, as the terms they agreed to are: a poll of the badge
// reads it from memory.

// MarksLoader reads what a person has read: by announcement id, whether they
// closed its bar too. It answers nil, without a query, while nothing is live:
// whatever is live later was published since, and marking it drops the copy.
type MarksLoader func(ctx context.Context, userID string) (map[string]bool, error)

// SetAnnouncementMarks gives the service the loader.
func (s *Service) SetAnnouncementMarks(f MarksLoader) { s.marksOf.Store(&f) }

func (s *Service) loadMarks(ctx context.Context, userID string) (map[string]bool, error) {
	if f := s.marksOf.Load(); f != nil {
		return (*f)(ctx, userID)
	}
	return nil, nil
}

// AnnouncementMarks is what the person has read, from the cached copy of their
// account; the map is shared and must not be changed.
func (s *Service) AnnouncementMarks(ctx context.Context, userID string) (map[string]bool, error) {
	c, err := s.entry(ctx, userID)
	if err != nil {
		return nil, err
	}
	return c.marks, c.marksErr
}

// MarksChanged drops the cached copy of a person who read or closed an
// announcement.
func (s *Service) MarksChanged(userID string) { s.dropUser(userID) }
