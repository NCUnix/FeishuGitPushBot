package bot

import "strings"

func configuredBotUser(login string) bool {
	login = strings.TrimSpace(login)
	for rest := C.Github.BotUsers; login != "" && rest != ""; {
		item, tail, more := strings.Cut(rest, ",")
		if strings.EqualFold(strings.TrimSpace(item), login) {
			return true
		}
		if !more {
			break
		}
		rest = tail
	}
	return false
}
func configuredBotEventActor(m map[string]any, logins ...string) (string, bool) {
	cands := []string{ext(m, "sender", "login"), ext(m, "workflow_run", "actor", "login"), ext(m, "workflow_run", "triggering_actor", "login")}
	for _, list := range [][]string{logins, cands} {
		for _, login := range list {
			if trimmed := strings.TrimSpace(login); configuredBotUser(trimmed) {
				return trimmed, true
			}
		}
	}
	return "", false
}
func botUserInteractionEvent(eventType string) bool { return botInteractionEvents[eventType] }

var botInteractionEvents = map[string]bool{"pull_request": true, "pull_request_review": true, "pull_request_review_comment": true, "issue_comment": true, "issues": true}
