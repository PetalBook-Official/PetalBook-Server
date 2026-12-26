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
