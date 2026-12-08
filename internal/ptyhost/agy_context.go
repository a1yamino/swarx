package ptyhost

import (
	"math"
	"strings"
	"time"

	"github.com/a1yamino/swarx/internal/protocol"
)

// ReportAGYActivityContext accepts reports only while their producer is the
// current foreground program. Equal reports can be retried after a lost reply.
func (s *Session) ReportAGYActivityContext(report protocol.AGYActivityContext) (protocol.PTYSession, error) {
	id := report.ConversationID
	if report.PID <= 0 || report.Revision == 0 || report.Revision > math.MaxInt64 ||
		(id != "" && protocol.NativeResumeID([]string{"agy", "--conversation", id}) != id) {
		return protocol.PTYSession{}, protocol.NewError(protocol.ErrInvalidArgument, "invalid AGY active conversation report")
	}
	title, _, _ := strings.Cut(strings.TrimSpace(report.ConversationTitle), "\n")
	if runes := []rune(title); len(runes) > 256 {
		title = string(runes[:256])
	}
	if id == "" {
		title = ""
	}
	report.ConversationTitle = strings.TrimSpace(title)
	s.mu.Lock()
	pid, argv := s.foregroundProgram()
	if s.exited || s.closed || pid != report.PID || !isAGYProgram(argv) {
		s.mu.Unlock()
		return protocol.PTYSession{}, protocol.NewError(protocol.ErrConflict, "AGY active conversation report is not from the foreground job")
	}
	if report.Revision <= s.agyContextRevision {
		current := s.agyContext
		retry := current != nil && current.PID == pid && s.agyContextRevision == report.Revision &&
			current.ConversationID == id && current.ConversationTitle == report.ConversationTitle
		s.mu.Unlock()
		if retry {
			return s.Metadata(), nil
		}
		return protocol.PTYSession{}, protocol.NewError(protocol.ErrConflict, "AGY active conversation report has been superseded")
	}
	s.updateForegroundLocked(pid, argv)
	if isShellCommand(argv[0]) {
		argv = argv[1:]
	}
	report.SkipPermissions = parseAGYArgs(argv).skipPermissions
	s.agyContextRevision = report.Revision
	if current := s.agyContext; current == nil || current.PID != pid || current.ConversationID != id ||
		current.SkipPermissions != report.SkipPermissions {
		s.agyContext = &report
		s.activityAt = time.Now().UTC()
	} else if current.ConversationTitle != report.ConversationTitle {
		// A rename changes presentation without renewing the identity used
		// to authorize bindings or terminal recovery.
		updated := *current
		updated.ConversationTitle = report.ConversationTitle
		s.agyContext = &updated
		s.activityAt = time.Now().UTC()
	}
	s.foregroundSessionID = id
	s.mu.Unlock()
	return s.Metadata(), nil
}
