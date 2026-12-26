package mail

// The mail of reports (Core's docs/api.md, "Reports and content rules"): a new report to who handles it, and what
// an administrator decided to whom it concerns. Neither carries a token, so both are kept across a restart.
const (
	KindReportReceived   = "report_received"
	KindModerationNotice = "moderation_notice"
)

func init() { Kinds = append(Kinds, KindReportReceived, KindModerationNotice) }

// ReportMail is what the two kinds say.
type ReportMail struct {
	// Site: the report is for the site's administrators (report_received).
	Site bool
	// Link is where the reports are read (report_received).
	Link string
	// The notice: what was reported and why, what was done, the handler's note, the new username after the profile
	// was cleared, and where to object ("" for Feedback). Overturned: the decision was withdrawn.
	Title, Category         string
	Actions                 []string
	Note, Username, Contact string
	Overturned              bool
}

// reportDone is the words of the actions taken, and of the reason.
func reportDone(r *ReportMail, categories, actions map[string]string) (done []string, category string) {
	category = categories[r.Category]
	if category == "" {
		category = categories["other"]
	}
	for _, a := range r.Actions {
		if w := actions[a]; w != "" {
			done = append(done, w)
		}
	}
	return done, category
}
