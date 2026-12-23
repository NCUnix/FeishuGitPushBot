package bot

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/uptrace/bun"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const workflowJobRescheduleDelay = 15 * time.Second
const avatarCacheMaxAge = 24 * time.Hour

func condDo(c bool, f func())             { pick(c, f, func() {})() }
func lazy[T any](c bool, a, b func() T) T { return pick(c, a, b)() }
func parseRFC(s string) time.Time         { t, _ := time.Parse(time.RFC3339, s); return t }
func replyExtra(m, e string)              { c := NewCard(); c.AddMarkdown(e); _, _ = ReplyToMessage(m, c) }
func collectLines(text, prefix string) []string {
	var out []string
	for line := range strings.SplitSeq(text, "\n") {
		if t := strings.TrimSpace(line); t != "" && strings.HasPrefix(t, prefix) {
			out = append(out, t)
		}
	}
	return out
}
func orStr(a, b string) string      { return pick(a != "", a, b) }
func repoWebURL(r string) string    { return pick(r != "", "https://github.com/"+r, "") }
func jsonString(v any) string       { b, _ := json.Marshal(v); return string(b) }
func getMergeWindow() time.Duration { return (time.Duration(C.Events.MergeWindow) * time.Minute) }
func getThreadReplyWindow() time.Duration {
	return (time.Duration(C.Events.ThreadReplyWindow) * time.Minute)
}
func nextWorkflowJobRetryAt(t time.Time) time.Time { return t.Add(workflowJobRescheduleDelay) }
func workflowJobAttempt(m map[string]any) int      { return runAttempt(m, "workflow_job") }
func condSet(q *bun.UpdateQuery, c bool, clause string, arg any) *bun.UpdateQuery {
	return lazy(c, func() *bun.UpdateQuery { return q.Set(clause, arg) }, func() *bun.UpdateQuery { return q })
}
func StartWorker() {
	condDo(DB == nil, func() { slog.Warn("Database not initialized, message worker will not start") })
	condDo(DB != nil, func() { go messageWorker() })
	condDo(DB != nil, func() { go imageRefreshWorker() })
}
func messageWorker() {
	slog.Info("Message worker started")
	for {
		event, err := claimNextWebhookEvent(context.Background())
		if err != nil {
			time.Sleep(pick(errors.Is(err, sql.ErrNoRows), 250*time.Millisecond, 2*time.Second))
			continue
		}
		if err := processWebhookEvent(*event); err != nil {
			slog.Error("Failed to process Webhook event", "id", event.ID, "error", err)
			_, _ = DB.NewUpdate().Model(event).Set("status = ?", "failed").Set("retry_count = retry_count + 1").Set("updated_at = ?", time.Now()).WherePK().Exec(context.Background())
		} else {
			_, _ = DB.NewUpdate().Model(event).Set("status = ?", "processed").Set("updated_at = ?", time.Now()).WherePK().Where("status = ?", "processing").Exec(context.Background())
		}
		time.Sleep(time.Second)
	}
}
func claimNextWebhookEvent(ctx context.Context) (*WebhookEvent, error) {
	var event WebhookEvent
	query := "UPDATE webhook_events SET status = 'processing', updated_at = NOW() WHERE id = (SELECT id FROM webhook_events WHERE (status = 'pending' AND updated_at <= NOW()) OR (status = 'failed' AND retry_count < 5 AND updated_at < ?) ORDER BY id ASC FOR UPDATE SKIP LOCKED LIMIT 1) RETURNING *"
	err := DB.NewRaw(query, time.Now().Add(-time.Minute)).Scan(ctx, &event)
	return pick(err == nil, &event, (*WebhookEvent)(nil)), err
}
func webhookMergeLockKey(eventType string, detail EventDetail, repo string) string {
	return pick(repo == "" || !detail.IsDeleted || eventType != "push", "", pick(detail.IsTag, "merge:tag-delete:", "merge:branch-delete:")+repo)
}
func sleepWithContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
func acquireEventLock(ctx context.Context, key string, ttl time.Duration) (func(), error) {
	if key == "" || DB == nil {
		return func() {}, nil
	}
	deadline, query := time.Now().Add(10*time.Second), "INSERT INTO event_locks (lock_key, expires_at) VALUES (?, ?) ON CONFLICT (lock_key) DO UPDATE SET expires_at = EXCLUDED.expires_at WHERE event_locks.expires_at < NOW() RETURNING lock_key"
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var got EventLock
		err := DB.NewRaw(query, key, time.Now().Add(ttl)).Scan(ctx, &got)
		if err == nil && got.LockKey == key {
			return func() {
				_, _ = DB.NewDelete().Model((*EventLock)(nil)).Where("lock_key = ?", key).Exec(context.Background())
			}, nil
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return nil, fmt.Errorf("timed out waiting for event lock %q", key)
		}
		if err := sleepWithContext(ctx, pick(remaining < 100*time.Millisecond, remaining, 100*time.Millisecond)); err != nil {
			return nil, err
		}
	}
}

type mergeSearch struct {
	githubID, githubIDLike, eventType, recordType, repoName string
	githubIDLikes                                           []string
	withinWindow                                            bool
}

func (s mergeSearch) where() (string, []any) {
	idOr, args := pick(s.githubID != "", []string{"github_id = ?"}, []string(nil)), pick(s.githubID != "", []any{s.githubID}, []any(nil))
	likes := append(pick(s.githubIDLike != "", []string{s.githubIDLike}, []string(nil)), s.githubIDLikes...)
	for _, l := range likes {
		idOr, args = append(idOr, "github_id LIKE ?"), append(args, l)
	}
	clauses := pick(len(idOr) > 0, []string{"(" + strings.Join(idOr, " OR ") + ")"}, []string(nil))
	for _, kv := range [][2]string{{"event_type", s.eventType}, {"record_type", s.recordType}, {"repo_name", s.repoName}} {
		condDo(kv[1] != "", func() { clauses, args = append(clauses, kv[0]+" = ?"), append(args, kv[1]) })
	}
	clauses, args = append(clauses, pick(s.withinWindow, []string{"updated_at > ?"}, []string(nil))...), append(args, pick(s.withinWindow, []any{time.Now().Add(-getMergeWindow())}, []any(nil))...)
	return orStr(strings.Join(clauses, " AND "), "1=1"), args
}
func tryMergeWithExisting(ctx context.Context, search mergeSearch, mergeFn func(old, new *EventDetail), headSHA string, eventID uint64, detail *EventDetail, repo, repoUrl, sender, senderUrl, avatarUrl, logMsg string) (bool, error) {
	var record MessageRecord
	cond, args := search.where()
	if err := DB.NewSelect().Model(&record).Where(cond, args...).Order("id DESC").Limit(1).Scan(ctx); err != nil {
		return pick(errors.Is(err, sql.ErrNoRows), false, true), pick(errors.Is(err, sql.ErrNoRows), nil, fmt.Errorf("failed to find existing message: %w", err))
	}
	prev := parseDetailJSON(record.Content)
	mergeFn(&prev, detail)
	card := buildCard5s(ctx, repo, sender, senderUrl, avatarUrl, *detail)
	if err := UpdateMessage(record.FeishuMessageID, card); err != nil {
		return pick(isMessageUpdateExpired(err), false, true), pick(isMessageUpdateExpired(err), nil, fmt.Errorf("failed to update message: %w", err))
	}
	cardJSON, avatars := card.String(), avatarList(detail.AuthorAvatars, avatarUrl)
	caches := fetchImageCaches(ctx, avatars)
	imageStatus := pick(slices.ContainsFunc(avatars, func(u string) bool { return caches[u].ImgKey == "" }), "pending", "done")
	uq := DB.NewUpdate().Model(&record).Set("content = ?", jsonString(detail)).Set("card_string = ?", cardJSON).Set("image_status = ?", imageStatus).Set("avatar_url = ?", avatarUrl).Set("sender = ?", sender).Set("sender_url = ?", senderUrl).Set("avatar_url2 = ?", avatarUrl).Set("updated_at = ?", time.Now()).WherePK()
	uq = condSet(condSet(uq, headSHA != "", "head_sha = ?", headSHA), eventID != 0, "event_id = ?", eventID)
	if _, err := uq.Exec(ctx); err != nil {
		return true, fmt.Errorf("failed to persist updated message: %w", err)
	}
	slog.Info(logMsg, "github_id", record.GithubID)
	return true, nil
}
func fetchImageCaches(ctx context.Context, urls []string) map[string]ImageCache {
	uniq := uniqueNonEmpty(urls)
	if DB == nil || len(uniq) == 0 {
		return nil
	}
	ctx = pick(ctx == nil, context.Background(), ctx)
	var rows []ImageCache
	if err := DB.NewSelect().Model(&rows).Where("url IN (?)", bun.In(uniq)).Scan(ctx); err != nil {
		return nil
	}
	out := make(map[string]ImageCache, len(rows))
	for _, row := range rows {
		out[row.URL] = row
	}
	return out
}
func uniqueNonEmpty(in []string) []string                   { return mergeStringSet(in, nil, false) }
func avatarList(a []string, b string) []string              { return pick(len(a) == 0 && b != "", []string{b}, a) }
func shouldUpdateWithinMergeWindow(et string, ci bool) bool { return !ci && !nonWindowMergeEvents[et] }
func isMessageUpdateExpired(err error) bool {
	return err != nil && (strings.Contains(strings.ToLower(err.Error()), "230031") || strings.Contains(strings.ToLower(err.Error()), "expired"))
}
func extractCIStatus(m map[string]any, eventType string) (status, conclusion string) {
	return pick(eventType == "workflow_run", orStr(mapStr(m, "workflow_run", "status"), mapStr(m, "action")), pick(ciEventTypes[eventType], mapStr(m, eventType, "status"), "")), pick(eventType == "workflow_run", mapStr(m, "workflow_run", "conclusion"), pick(ciEventTypes[eventType], mapStr(m, eventType, "conclusion"), ""))
}
func runAttempt(m map[string]any, key string) int {
	n, err := strconv.Atoi(mapStr(m, key, "run_attempt"))
	return pick(err != nil || n <= 0, 1, n)
}
func workflowRunBaseID(m map[string]any) string {
	return repoWebPrefix("wf:", mapStr(m, "workflow_run", "id"))
}
func repoWebPrefix(p, s string) string { return pick(s != "", p+s, "") }
func workflowRunPRNumber(m map[string]any) string {
	prs, _ := m["pull_requests"].([]any)
	if len(prs) == 0 {
		return ""
	}
	pr, _ := prs[0].(map[string]any)
	switch num := pr["number"].(type) {
	case float64:
		return strconv.Itoa(int(num))
	case int:
		return strconv.Itoa(num)
	case int64:
		return strconv.FormatInt(num, 10)
	case string:
		return num
	}
	return ""
}
func workflowRunAttemptID(m map[string]any) string {
	return pick(workflowRunBaseID(m) == "" || (runAttempt(m, "workflow_run")) <= 1, workflowRunBaseID(m), workflowRunBaseID(m)+":attempt:"+strconv.Itoa((runAttempt(m, "workflow_run"))))
}
func buildCardWithTimeout(ctx context.Context, repo, sender, senderUrl, avatarUrl string, detail EventDetail) (*Card, error) {
	buildCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	card, err := BuildCard(buildCtx, repo, sender, senderUrl, avatarUrl, detail), buildCtx.Err()
	return pick(err != nil, (*Card)(nil), card), pick[error](err != nil, fmt.Errorf("failed to build card: %w", err), nil)
}
func buildCard5s(ctx context.Context, repo, sender, senderUrl, avatarUrl string, detail EventDetail) *Card {
	buildCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return BuildCard(buildCtx, repo, sender, senderUrl, avatarUrl, detail)
}
func nextWorkflowStartedAt(current time.Time, reset bool, m map[string]any, status, conclusion string) time.Time {
	ok, started := status == "in_progress" && conclusion == "" && (reset || current.IsZero()), (parseRFC(mapStr(m, "workflow_run", "run_started_at")))
	return pick(!ok, current, pick(!started.IsZero(), started, time.Now()))
}
func applyWorkflowTriggeringActor(m map[string]any, sender, senderUrl, avatarUrl string) (string, string, string) {
	login := mapStr(m, "workflow_run", "triggering_actor", "login")
	return pick(login != "", login, sender), pick(login != "", orStr(mapStr(m, "workflow_run", "triggering_actor", "html_url"), senderUrl), senderUrl), pick(login != "", orStr(mapStr(m, "workflow_run", "triggering_actor", "avatar_url"), avatarUrl), avatarUrl)
}
func workflowRunDisplayName(m map[string]any, fallback string) string {
	name := orStr(orStr(mapStr(m, "workflow_run", "name"), cleanCIStatusDisplayName(fallback)), "Workflow")
	return name + pick((runAttempt(m, "workflow_run")) > 1, " (attempt #"+strconv.Itoa((runAttempt(m, "workflow_run")))+")", "")
}
func setCIStatusForWorkflowRun(m map[string]any, detail *EventDetail, status, conclusion, ref string) {
	cs := CIStatus{WorkflowName: workflowRunDisplayName(m, detail.Title), Status: status, Conclusion: conclusion, Ref: ref, UpdatedAt: detail.EventTime}
	cs.RunID, _ = strconv.ParseInt(mapStr(m, "workflow_run", "id"), 10, 64)
	cs.Duration = pick(conclusion != "", workflowRunDuration(m), "")
	detail.CIStatuses = []CIStatus{cs}
}
func workflowJobStatus(m map[string]any, detail EventDetail, ref string) CIStatus {
	status, conclusion := extractCIStatus(m, "workflow_job")
	runID, _ := strconv.ParseInt(mapStr(m, "workflow_job", "run_id"), 10, 64)
	started, err1 := time.Parse(time.RFC3339, mapStr(m, "workflow_job", "started_at"))
	ended, err2 := time.Parse(time.RFC3339, mapStr(m, "workflow_job", "completed_at"))
	duration := pick(conclusion != "" && err1 == nil && err2 == nil, FormatDuration(ended.Sub(started)), "")
	return CIStatus{WorkflowName: "job:" + orStr(mapStr(m, "workflow_job", "id"), mapStr(m, "workflow_job", "name")), JobName: mapStr(m, "workflow_job", "name"), Status: status, Conclusion: conclusion, RunID: runID, ParentRunID: runID, Ref: ref, Duration: duration, UpdatedAt: detail.EventTime}
}
func upsertCIStatus(statuses []CIStatus, status CIStatus) []CIStatus {
	i := slices.IndexFunc(statuses, func(s CIStatus) bool { return s.WorkflowName == status.WorkflowName })
	return lazy(i >= 0, func() []CIStatus { statuses[i] = status; return statuses }, func() []CIStatus { return append(statuses, status) })
}
func firstRecord(ctx context.Context, cond, order string, args ...any) *MessageRecord {
	var r MessageRecord
	return pick(cond != "" && DB.NewSelect().Model(&r).Where(cond, args...).Order(order).Limit(1).Scan(ctx) == nil, &r, (*MessageRecord)(nil))
}
func findMessageRecordByGithubID(ctx context.Context, githubID string) *MessageRecord {
	return firstRecord(ctx, pick(githubID != "", "github_id = ?", ""), "id DESC", githubID)
}
func findWorkflowRunRecordForJob(ctx context.Context, repo string, m map[string]any) *MessageRecord {
	runID := mapStr(m, "workflow_job", "run_id")
	if repo == "" || runID == "" || DB == nil {
		return nil
	}
	baseID := "wf:" + runID
	pattern := escapeSQLLikePattern(baseID) + ":attempt:%"
	var records []MessageRecord
	if err := DB.NewSelect().Model(&records).Where("repo_name = ?", repo).Where("event_type = ?", "workflow_run").Where("(github_id = ? OR github_id LIKE ? ESCAPE '\\')", baseID, pattern).Order("updated_at DESC", "id DESC").Scan(ctx); err != nil {
		return nil
	}
	return selectWorkflowRunRecordForJob(records, baseID, workflowJobAttempt(m), time.Now())
}
func selectWorkflowRunRecordForJob(records []MessageRecord, baseID string, jobAttempt int, now time.Time) *MessageRecord {
	if baseID == "" {
		return nil
	}
	jobAttempt = pick(jobAttempt > 0, jobAttempt, 1)
	exactID := baseID + pick(jobAttempt > 1, ":attempt:"+strconv.Itoa(jobAttempt), "")
	if i := slices.IndexFunc(records, func(r MessageRecord) bool { return r.GithubID == exactID }); i >= 0 {
		return &records[i]
	}
	cutoff, fallback := now.Add(-getMergeWindow()), (*MessageRecord)(nil)
	for i := range records {
		if attempt, ok := workflowRunRecordAttempt(records[i].GithubID, baseID); !ok || attempt > jobAttempt || !records[i].UpdatedAt.After(cutoff) {
			continue
		}
		fallback = pick(fallback == nil || records[i].UpdatedAt.After(fallback.UpdatedAt) || (records[i].UpdatedAt.Equal(fallback.UpdatedAt) && records[i].ID > fallback.ID), &records[i], fallback)
	}
	return fallback
}
func workflowRunRecordAttempt(githubID, baseID string) (int, bool) {
	suffix, hasAttempt := strings.CutPrefix(githubID, baseID+":attempt:")
	n, err := strconv.Atoi(suffix)
	ok := githubID == baseID || (hasAttempt && err == nil && n > 0)
	return pick(githubID == baseID, 1, pick(ok, n, 0)), ok
}

var sqlLikeEscaper = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

func escapeSQLLikePattern(pattern string) string { return sqlLikeEscaper.Replace(pattern) }
func findPreviousWorkflowRunRecord(ctx context.Context, repo, baseID, currentID string) *MessageRecord {
	if repo == "" || baseID == "" || DB == nil {
		return nil
	}
	pattern := escapeSQLLikePattern(baseID) + ":attempt:%"
	var r MessageRecord
	if err := DB.NewSelect().Model(&r).Where("repo_name = ? AND event_type = 'workflow_run' AND github_id != ? AND (github_id = ? OR github_id LIKE ? ESCAPE '\\')", repo, currentID, baseID, pattern).Order("updated_at DESC", "id DESC").Limit(1).Scan(ctx); err != nil {
		return nil
	}
	return &r
}
func resetWorkflowTimeoutNotification(ctx context.Context, record *MessageRecord) {
	if record == nil || DB == nil {
		return
	}
	_, _ = DB.NewUpdate().Model(record).Set("timeout_notified = ?", false).WherePK().Where("timeout_notified = ?", true).Exec(ctx)
	record.TimeoutNotified = false
}
func claimWorkflowTimeoutNotification(ctx context.Context, record *MessageRecord) bool {
	if record == nil || DB == nil {
		return false
	}
	res, err := DB.NewUpdate().Model(record).Set("timeout_notified = ?", true).WherePK().Where("timeout_notified = ?", false).Exec(ctx)
	if err != nil {
		slog.Warn("Failed to claim workflow timeout notification", "github_id", record.GithubID, "error", err)
		return false
	}
	if affected, err := res.RowsAffected(); err != nil || affected == 0 {
		return false
	}
	record.TimeoutNotified = true
	return true
}
func maybeSendWorkflowTimeoutNotification(ctx context.Context, record *MessageRecord, status, conclusion, title string) {
	if record == nil || conclusion != "" || status != "in_progress" || record.WorkflowStartedAt.IsZero() || time.Since(record.WorkflowStartedAt) <= 10*time.Minute || record.TimeoutNotified || !claimWorkflowTimeoutNotification(ctx, record) {
		return
	}
	if err := sendTimeoutNotification(record.FeishuMessageID, title, record.WorkflowStartedAt); err != nil {
		slog.Error("Failed to send timeout notification", "github_id", record.GithubID, "error", err)
	}
}
func deliverCard(card *Card, rec *MessageRecord, sendFmt, updFmt string) (string, error) {
	oldParent := rec.ParentMsgID
	if oldParent != "" {
		msgID, err := SendToChat("", card)
		if err != nil {
			return oldParent, fmt.Errorf(sendFmt, err)
		}
		rec.FeishuMessageID, rec.ParentMsgID = msgID, ""
		return oldParent, nil
	}
	if err := UpdateMessage(rec.FeishuMessageID, card); err != nil {
		return oldParent, pick[error](updFmt != "", fmt.Errorf(pick(updFmt != "", updFmt, "%w"), err), err)
	}
	return oldParent, nil
}
func parseDetailJSON(s string) (d EventDetail) { _ = json.Unmarshal([]byte(s), &d); return d }
func buildAndDeliverCard(ctx context.Context, rec *MessageRecord, d EventDetail, repo, sender, senderURL, avatarURL, sendFmt, updFmt string) (string, string, bool, error) {
	card, err := buildCardWithTimeout(ctx, repo, sender, senderURL, avatarURL, d)
	if err != nil {
		return "", "", false, err
	}
	oldMsgID := rec.FeishuMessageID
	oldParent, err := deliverCard(card, rec, sendFmt, updFmt)
	return card.String(), oldParent, rec.FeishuMessageID != oldMsgID, err
}
func updateWorkflowRunRecordWithJob(ctx context.Context, record *MessageRecord, event WebhookEvent, m map[string]any, jobDetail EventDetail, repo, sender, senderUrl, avatarUrl, ref, sha string) (EventDetail, string, error) {
	if record == nil {
		return EventDetail{}, "", nil
	}
	d := parseDetailJSON(record.Content)
	d.RepoURL, d.RepoName, d.EventTime = orStr(d.RepoURL, orStr(mapStr(m, "repository", "html_url"), repoWebURL(record.RepoName))), orStr(d.RepoName, repo), orStr(d.EventTime, jobDetail.EventTime)
	d.CIStatuses = upsertCIStatus(d.CIStatuses, workflowJobStatus(m, jobDetail, ref))
	cardJSON, oldParent, moved, err := buildAndDeliverCard(ctx, record, d, orStr(record.RepoName, repo), orStr(record.Sender, sender), orStr(record.SenderURL, senderUrl), orStr(record.AvatarURL2, avatarUrl), "failed to send standalone workflow card: %w", "failed to update workflow card with job: %w")
	if err != nil {
		return EventDetail{}, "", err
	}
	q := DB.NewUpdate().Model(record).Set("content = ?", jsonString(d)).Set("card_string = ?", cardJSON).Set("event_id = ?", event.ID).Set("updated_at = ?", time.Now()).WherePK()
	q = condSet(condSet(condSet(q, moved, "feishu_message_id = ?", record.FeishuMessageID), oldParent != "", "parent_msg_id = ?", ""), sha != "", "head_sha = ?", sha)
	if _, err = q.Exec(ctx); err != nil {
		return EventDetail{}, "", err
	}
	clearParentIfNeeded(ctx, oldParent)
	return d, cardJSON, nil
}
func mergePrevJobStatuses(content string, detail *EventDetail) {
	var prev EventDetail
	if json.Unmarshal([]byte(content), &prev) != nil {
		return
	}
	runID := slices.Concat(detail.CIStatuses, []CIStatus{{}})[0].RunID
	for _, cs := range prev.CIStatuses {
		condDo(strings.HasPrefix(cs.WorkflowName, "job:") && (runID == 0 || cs.ParentRunID == runID), func() { detail.CIStatuses = upsertCIStatus(detail.CIStatuses, cs) })
	}
}
func updateWorkflowRunRecord(ctx context.Context, record *MessageRecord, newGithubID string, event WebhookEvent, m map[string]any, detail EventDetail, repo, sender, senderUrl, avatarUrl, ref, sha string) error {
	if record == nil {
		return nil
	}
	status, conclusion := extractCIStatus(m, event.EventType)
	setCIStatusForWorkflowRun(m, &detail, status, conclusion, ref)
	switching := newGithubID != "" && newGithubID != record.GithubID
	condDo(conclusion != "" || switching, func() { resetWorkflowTimeoutNotification(ctx, record) })
	condDo(!switching, func() { mergePrevJobStatuses(record.Content, &detail) })
	startedAt, timeoutRecord := nextWorkflowStartedAt(record.WorkflowStartedAt, switching, m, status, conclusion), *record
	timeoutRecord.WorkflowStartedAt = startedAt
	maybeSendWorkflowTimeoutNotification(ctx, &timeoutRecord, status, conclusion, detail.Title)
	cardJSON, oldParent, moved, err := buildAndDeliverCard(ctx, record, detail, repo, sender, senderUrl, avatarUrl, "failed to send standalone workflow card: %w", "")
	if err != nil {
		return err
	}
	q := DB.NewUpdate().Model(record).Set("content = ?", jsonString(detail)).Set("card_string = ?", cardJSON).Set("event_id = ?", event.ID).Set("workflow_started_at = ?", startedAt).Set("head_sha = ?", sha).Set("sender = ?", sender).Set("sender_url = ?", senderUrl).Set("avatar_url2 = ?", avatarUrl).Set("updated_at = ?", time.Now()).WherePK()
	q = condSet(condSet(condSet(q, switching, "github_id = ?", newGithubID), moved, "feishu_message_id = ?", record.FeishuMessageID), oldParent != "", "parent_msg_id = ?", "")
	_, err = q.Exec(ctx)
	condDo(err == nil, func() { clearParentIfNeeded(ctx, oldParent) })
	return err
}
func workflowRunRerunNotice(m map[string]any, sender string) string {
	attempt := (runAttempt(m, "workflow_run"))
	if attempt <= 1 {
		return ""
	}
	actor, actorURL := orStr(mapStr(m, "workflow_run", "triggering_actor", "login"), sender), mapStr(m, "workflow_run", "triggering_actor", "html_url")
	actorText := pick(actorURL != "" && actor != "", "["+actor+"]("+actorURL+")", actor)
	attemptText, url := "attempt #"+strconv.Itoa(attempt), mapStr(m, "workflow_run", "html_url")
	return "🔁 This workflow was rerun as " + pick(url != "", "["+attemptText+"]("+url+")", attemptText) + pick(actorText == "", "", " by "+actorText) + "."
}
func tryMarkPreviousWorkflowRunRerun(ctx context.Context, record *MessageRecord, m map[string]any, repo, repoUrl, sender, senderUrl, avatarUrl string) {
	notice := workflowRunRerunNotice(m, sender)
	if record == nil || notice == "" {
		return
	}
	d := parseDetailJSON(record.Content)
	d.Notice, d.RepoName, d.RepoURL = notice, orStr(d.RepoName, repo), orStr(d.RepoURL, repoUrl)
	card, err := buildCardWithTimeout(ctx, repo, orStr(record.Sender, sender), orStr(record.SenderURL, senderUrl), orStr(record.AvatarURL2, orStr(record.AvatarURL, avatarUrl)), d)
	if err != nil {
		slog.Warn("Failed to build previous workflow rerun notice card", "github_id", record.GithubID, "message_id", record.FeishuMessageID, "error", err)
		return
	}
	if err := UpdateMessage(record.FeishuMessageID, card); err != nil {
		slog.Warn("Failed to mark previous workflow message after rerun", "github_id", record.GithubID, "message_id", record.FeishuMessageID, "error", err)
		return
	}
	_, _ = DB.NewUpdate().Model(record).Set("content = ?", jsonString(d)).Set("card_string = ?", card.String()).WherePK().Exec(ctx)
	slog.Info("Previous workflow message marked after rerun", "github_id", record.GithubID, "message_id", record.FeishuMessageID)
}
func workflowRunDuration(m map[string]any) string {
	started, err1 := time.Parse(time.RFC3339, mapStr(m, "workflow_run", "run_started_at"))
	updated, err2 := time.Parse(time.RFC3339, mapStr(m, "workflow_run", "updated_at"))
	return pick(err1 == nil && err2 == nil, FormatDuration(updated.Sub(started)), "")
}
func sendTimeoutNotification(parentMsgID, title string, startedAt time.Time) error {
	card := NewCard()
	card.Header.Title, card.Header.Template = CardText{Tag: "plain_text", Content: "⏰ Workflow 运行超时提醒"}, "orange"
	card.AddMarkdown("**" + title + "** 已经运行 **" + time.Since(startedAt).Round(time.Minute).String() + "**，请检查是否卡住")
	_, err := ReplyToMessage(parentMsgID, card)
	return err
}
func mergeRefs(oldText, newText string) string {
	return strings.Join((mergeStringSet(extractRefs(oldText), extractRefs(newText), false)), "\n")
}
func memberTrackingID(m map[string]any, repo string) string {
	return pick(repo == "" || orStr(mapStr(m, "member", "id"), mapStr(m, "member", "login")) == "", "", "member:"+repo+":"+orStr(mapStr(m, "member", "id"), mapStr(m, "member", "login")))
}
func mergeMemberDetails(old, new *EventDetail) {
	merged := mergeMemberOperationLines(memberOperationLines(old.Text), memberOperationLines(new.Text))
	new.Text, new.Title, new.Action, new.EventCount = strings.Join(merged, "\n"), "👤 Member updates", "updated", len(merged)
	spanEventTime(old, new)
	new.AuthorLogins, new.AuthorAvatars = mergeStringSet(old.AuthorLogins, new.AuthorLogins, false), mergeStringSet(old.AuthorAvatars, new.AuthorAvatars, false)
}
func spanEventTime(old, new *EventDetail) {
	end := new.EventTime
	new.EventTime, new.EventTimeEnd = pick(old.EventTime != "", old.EventTime, end), end
}
func memberOperationLines(text string) []string {
	if dash := collectLines(text, "- "); len(dash) > 0 {
		return dash
	}
	if line := legacyMemberLine(text); line != "" {
		return []string{line}
	}
	all := collectLines(text, "")
	return pick(len(all) > 0, []string{"- " + strings.Join(all, "; ")}, nil)
}
func mergeMemberOperationLines(o, n []string) []string { return mergeStringSet(o, n, true) }
func mergeStringSet(a, b []string, trim bool) []string {
	out, seen := make([]string, 0, len(a)+len(b)), make(map[string]bool, len(a)+len(b))
	for _, group := range [2][]string{a, b} {
		for _, s := range group {
			s = pick(trim, strings.TrimSpace(s), s)
			if s != "" && !seen[s] {
				seen[s], out = true, append(out, s)
			}
		}
	}
	return out
}
func legacyMemberLine(text string) string {
	action, member, by := legacyMemberField(text, "Action:"), legacyMemberField(text, "Member:"), legacyMemberField(text, "By:")
	return pick(action == "" || member == "", "", "- **"+action+"** member **"+member+"**"+pick(by != "" && by != member, " by **"+by+"**", ""))
}
func legacyMemberField(text, prefix string) string {
	lp := strings.ToLower(prefix)
	for line := range strings.SplitSeq(text, "\n") {
		if t := strings.TrimSpace(line); strings.HasPrefix(strings.ToLower(t), lp) && len(t) >= len(prefix) {
			return trimMarkdownBold(t[len(prefix):])
		}
	}
	return ""
}
func trimMarkdownBold(s string) string {
	for s = strings.TrimSpace(s); len(s) >= 4 && strings.HasPrefix(s, "**") && strings.HasSuffix(s, "**"); s = strings.TrimSpace(s[2 : len(s)-2]) {
	}
	return s
}
func clearParentIfNeeded(ctx context.Context, parentMsgID string) {
	condDo(parentMsgID != "", func() { clearParentCardCI(ctx, parentMsgID) })
}
func clearParentCardCI(ctx context.Context, parentMsgID string) {
	updateParentCardCIState(ctx, parentMsgID, true)
}
func updateParentCardCIState(ctx context.Context, parentMsgID string, clear bool) {
	if parentMsgID == "" || DB == nil {
		return
	}
	parent := firstRecord(ctx, "feishu_message_id = ? AND event_type NOT IN ('workflow_run', 'workflow_job', 'check_run', 'check_suite')", "id ASC", parentMsgID)
	if parent == nil {
		return
	}
	d := parseDetailJSON(parent.Content)
	if clear && len(d.CIStatuses) == 0 {
		return
	}
	d.CIStatuses = pick(clear, nil, getCIStatusesForParent(ctx, parentMsgID))
	d.RepoURL = orStr(d.RepoURL, repoWebURL(parent.RepoName))
	card := buildCard5s(ctx, parent.RepoName, parent.Sender, parent.SenderURL, parent.AvatarURL2, d)
	if err := UpdateMessage(parentMsgID, card); err != nil {
		slog.Error(pick(clear, "Failed to clear CI status from parent card", "Failed to update parent card with CI status"), "parent", parentMsgID, "error", err)
		return
	}
	_, _ = DB.NewUpdate().Model(parent).Set("content = ?", jsonString(d)).Set("card_string = ?", card.String()).Set("updated_at = ?", time.Now()).WherePK().Exec(ctx)
}
func detectPRMerge(ctx context.Context, event WebhookEvent, m map[string]any, detail *EventDetail, repo, repoUrl, sender, senderUrl, avatarUrl, sha string) bool {
	hc, _ := m["head_commit"].(map[string]any)
	prNum := extractPRNumber(mapStr(hc, "message"))
	if event.EventType != "push" || detail.IsTag || detail.IsDeleted || hc == nil || prNum == "" {
		return false
	}
	prID := "pr:" + repo + ":" + prNum
	rec := firstRecord(ctx, "github_id = ?", "id DESC", prID)
	if rec == nil {
		return false
	}
	prDetail := parseDetailJSON(rec.Content)
	prDetail.Text = pick(detail.Text != "", prDetail.Text+pick(prDetail.Text != "", "\n", "")+detail.Text, prDetail.Text)
	prDetail.EventTimeEnd, prDetail.RepoURL = orStr(detail.EventTime, prDetail.EventTimeEnd), repoUrl
	card := buildCard5s(ctx, repo, sender, senderUrl, avatarUrl, prDetail)
	if err := UpdateMessage(rec.FeishuMessageID, card); err != nil {
		slog.Error("Failed to update PR card with merge commits", "pr", prID, "error", err)
		return false
	}
	_, _ = condSet(DB.NewUpdate().Model(rec).Set("content = ?", jsonString(prDetail)).Set("card_string = ?", card.String()).Set("updated_at = ?", time.Now()).WherePK(), sha != "", "head_sha = ?", sha).Exec(ctx)
	slog.Info("PR merge detected, commits added to PR card", "pr", prID)
	return true
}
func mapStr(m map[string]any, keys ...string) string { return ext(m, keys...) }
func firstMapStr(m map[string]any, paths ...[]string) string {
	for _, p := range paths {
		if s := mapStr(m, p...); s != "" {
			return s
		}
	}
	return ""
}

var shaFallbackPaths = [][]string{{"pull_request", "head", "sha"}, {"workflow_run", "head_sha"}, {"workflow_job", "head_sha"}, {"check_run", "head_sha"}, {"check_suite", "head_sha"}}
var nonWindowMergeEvents = map[string]bool{"push": true, "create": true, "delete": true, "issue_comment": true, "pull_request_review_comment": true, "member": true}
var ciEventTypes = map[string]bool{"workflow_run": true, "workflow_job": true, "check_run": true, "check_suite": true}
var adminEventTypes = map[string]bool{"ping": true, "meta": true, "installation": true, "installation_repositories": true, "installation_target": true, "github_app_authorization": true, "marketplace_purchase": true, "registry_package": true, "content_reference": true, "custom_property": true, "custom_property_values": true, "repository_import": true, "secret_scanning_alert_location": true, "deployment_protection_rule": true, "deployment_review": true, "user": true, "sponsorship": true}
var interactionEvents = map[string]bool{"issue_comment": true, "pull_request_review_comment": true, "pull_request_review": true, "pull_request_review_thread": true, "pull_request": true, "issues": true, "discussion_comment": true, "commit_comment": true}
var actionByEvent = map[string]string{"issue_comment": "created", "pull_request_review_comment": "created", "pull_request_review": "submitted"}

func shouldSkipAction(et, action string) bool {
	return actionByEvent[et] != "" && actionByEvent[et] != action
}
func eventSHA(ctx context.Context, eventType string, m map[string]any, repo string) string {
	sha, after := mapStr(m, "head_commit", "id"), mapStr(m, "after")
	sha = pick(sha == "" && eventType == "push" && after != "" && !strings.HasPrefix(after, "0000000000"), after, sha)
	sha = orStr(sha, firstMapStr(m, shaFallbackPaths...))
	condDo(sha == "" && eventType == "create" && mapStr(m, "ref_type") == "tag", func() {
		if rec := firstRecord(ctx, "repo_name = ? AND event_type = 'push' AND ref = ? AND head_sha != ''", "id DESC", repo, "refs/tags/"+mapStr(m, "ref")); rec != nil {
			sha = rec.HeadSHA
		}
	})
	return sha
}

type trackingSpec struct {
	prefix string
	paths  [][]string
}

func spec(prefix string, paths ...string) trackingSpec {
	s := trackingSpec{prefix: prefix, paths: make([][]string, len(paths))}
	for i, p := range paths {
		s.paths[i] = strings.Split(p, ".")
	}
	return s
}

var trackingSpecs = map[string]trackingSpec{"create": spec("create", "repository.full_name", "ref_type", "ref"), "delete": spec("delete", "repository.full_name", "ref_type", "ref"), "release": spec("release", "repository.full_name", "release.tag_name"), "pull_request": spec("pr", "repository.full_name", "pull_request.number"), "issues": spec("issue", "repository.full_name", "issue.number"), "issue_comment": spec("comment", "repository.full_name", "issue.number"), "pull_request_review_comment": spec("prcomment", "repository.full_name", "pull_request.number"), "pull_request_review": spec("prreview", "repository.full_name", "pull_request.number"), "commit_comment": spec("commit_comment", "repository.full_name", "comment.id"), "deployment": spec("deployment", "repository.full_name", "deployment.id"), "deployment_status": spec("deployment", "repository.full_name", "deployment.id"), "discussion": spec("discussion", "repository.full_name", "discussion.number"), "discussion_comment": spec("discussion", "repository.full_name", "discussion.number"), "label": spec("label", "repository.full_name", "label.id"), "milestone": spec("milestone", "repository.full_name", "milestone.number"), "pull_request_review_thread": spec("prthread", "repository.full_name", "pull_request.number"), "status": spec("status", "repository.full_name", "sha", "context"), "branch_protection_rule": spec("bprule", "repository.full_name", "rule.id"), "branch_protection_configuration": spec("bpconfig", "repository.full_name", "action"), "repository_ruleset": spec("ruleset", "repository.full_name", "repository_ruleset.id"), "repository_advisory": spec("repository_advisory", "repository.full_name", "repository_advisory.ghsa_id"), "repository": spec("repository", "repository.full_name", "action"), "public": spec("public", "repository.full_name"), "membership": spec("membership", "organization.login", "team.id", "member.id", "action"), "team": spec("team", "repository.full_name", "team.id", "action"), "organization": spec("organization", "organization.login", "membership.user.id", "action"), "org_block": spec("org_block", "organization.login", "blocked_user.id", "action"), "security_and_analysis": spec("security_analysis", "repository.full_name"), "personal_access_token_request": spec("pat_request", "organization.login", "personal_access_token_request.id"), "deploy_key": spec("deploy_key", "repository.full_name", "key.id", "action"), "code_scanning_alert": spec("codescan", "repository.full_name", "alert.number"), "dependabot_alert": spec("dependabot", "repository.full_name", "alert.number"), "secret_scanning_alert": spec("secretscan", "repository.full_name", "alert.number"), "repository_vulnerability_alert": spec("vulnalert", "repository.full_name", "alert.id"), "security_advisory": spec("advisory", "repository.full_name", "security_advisory.ghsa_id"), "team_add": spec("team_add", "repository.full_name", "team.id"), "page_build": spec("page_build", "repository.full_name"), "workflow_job": spec("wfjob", "workflow_job.id"), "check_run": spec("wf", "check_run.check_suite.id"), "check_suite": spec("wf", "check_suite.id")}
var specialTrackingID = map[string]func(map[string]any, string, string, string) string{"workflow_run": func(m map[string]any, _, _, _ string) string { return workflowRunAttemptID(m) }, "push": func(_ map[string]any, repo, ref, _ string) string { return "push:" + repo + ":" + ref }, "member": func(m map[string]any, repo, _, _ string) string { return memberTrackingID(m, repo) }}

func webhookTrackingID(eventType string, m map[string]any, repo, ref, sha string) string {
	if fn, ok := specialTrackingID[eventType]; ok {
		return fn(m, repo, ref, sha)
	}
	if s, ok := trackingSpecs[eventType]; ok {
		parts := make([]string, len(s.paths)+1)
		parts[0] = s.prefix
		for i, p := range s.paths {
			parts[i+1] = mapStr(m, p...)
		}
		return strings.Join(parts, ":")
	}
	return pick(sha != "", sha, repoWebPrefix("issue:"+repo+":", mapStr(m, "issue", "number")))
}

type mergeRule struct {
	et, et2, action, p1, s1, p2, s2, title, numKey, log string
	flags, srch, mrg                                    uint8
	needID, headSHA                                     bool
}

const fTag, fNoTag, fDel, fNoDel, fText uint8 = 1, 2, 4, 8, 16
const sType, sWin, sMember, sPush, sLikes, sTagLike uint8 = 0, 1, 2, 3, 4, 5
const mReplace, mMember, mPush, mDelete, mTag, mComment uint8 = 0, 1, 2, 3, 4, 5

func (r mergeRule) match(et string, d EventDetail, id, action string) bool {
	okET, f := et == r.et || (r.et2 != "" && et == r.et2), r.flags
	okD := (f&fTag == 0 || d.IsTag) && (f&fNoTag == 0 || !d.IsTag) && (f&fDel == 0 || d.IsDeleted) && (f&fNoDel == 0 || !d.IsDeleted) && (f&fText == 0 || d.Text != "")
	return okET && okD && (!r.needID || id != "") && (r.action == "" || action == r.action)
}
func (r mergeRule) search(id, repo string) mergeSearch {
	return [6]mergeSearch{{githubID: id, eventType: r.et}, {githubID: id, withinWindow: true}, {githubID: id, githubIDLike: id + ":%", eventType: r.et, withinWindow: true}, {githubID: id, recordType: "normal", withinWindow: true}, {githubIDLikes: []string{r.p1 + repo + r.s1, r.p2 + repo + r.s2}, recordType: "deleted", repoName: repo, withinWindow: true}, {githubIDLike: r.p1 + repo + r.s1, repoName: repo, withinWindow: true}}[r.srch]
}
func mergeKeepText(o, n *EventDetail) { n.Text = pick(o.Text != "", o.Text+"\n---\n"+n.Text, n.Text) }
func (r mergeRule) applyMerge(old, new *EventDetail, repo string, m map[string]any) {
	switch r.mrg {
	case mMember:
		mergeMemberDetails(old, new)
	case mPush:
		new.Text, new.Title = old.Text+"\n---\n"+new.Text, "🍏 Branch Push"
		new.EventCount, new.CommitCount = strings.Count(new.Text, "\n")+1, old.CommitCount+new.CommitCount
	case mDelete:
		new.Text = pick(old.Text != "", mergeRefs(old.Text, new.Text), new.Text)
		new.Title, new.RefName, new.RefURL = r.title+repo, "", ""
	case mTag:
		mergeKeepText(old, new)
		new.Title, new.RefName, new.RefURL = r.title+repo, "", ""
	case mComment:
		mergeKeepText(old, new)
		new.Title, new.Action, new.EventCount = r.title+mapStr(m, r.numKey, "number"), "created", old.EventCount+1
	}
	condDo(r.mrg != mMember && r.mrg != mReplace, func() { spanEventTime(old, new) })
}

type eventScope struct {
	ctx                                                                     context.Context
	event                                                                   WebhookEvent
	m                                                                       map[string]any
	detail                                                                  *EventDetail
	githubID, repo, repoUrl, sender, senderUrl, avatarUrl, sha, ref, action string
}

func (s *eventScope) updateWFRun(rec *MessageRecord, newID, logMsg, errFmt string) error {
	if err := updateWorkflowRunRecord(s.ctx, rec, newID, s.event, s.m, *s.detail, s.repo, s.sender, s.senderUrl, s.avatarUrl, s.ref, s.sha); err != nil {
		return fmt.Errorf(errFmt, err)
	}
	slog.Info(logMsg, "github_id", s.githubID, "attempt", (runAttempt(s.m, "workflow_run")))
	return nil
}
func (s *eventScope) applyRules(rules []mergeRule) (bool, error) {
	for _, r := range rules {
		if !r.match(s.event.EventType, *s.detail, s.githubID, s.action) {
			continue
		}
		s.detail.EventCount = pick(r.mrg == mPush, strings.Count(s.detail.Text, "\n")+1, s.detail.EventCount)
		merged, err := tryMergeWithExisting(s.ctx, r.search(s.githubID, s.repo), func(o, n *EventDetail) { r.applyMerge(o, n, s.repo, s.m) }, pick(r.headSHA, s.sha, ""), s.event.ID, s.detail, s.repo, s.repoUrl, s.sender, s.senderUrl, s.avatarUrl, r.log)
		if merged {
			return true, err
		}
	}
	return false, nil
}

// 规则顺序与基线 4.2 至 4.5a 一致；前 5 条在 detectPRMerge 之前执行，后 6 条在其后执行。
var eventMergeRules = []mergeRule{{et: "release", needID: true, srch: sType, mrg: mReplace, log: "Release card updated"}, {et: "deployment", needID: true, srch: sType, mrg: mReplace, log: "Deployment card updated"}, {et: "deployment_status", needID: true, srch: sWin, mrg: mReplace, log: "Deployment status updated"}, {et: "member", needID: true, srch: sMember, mrg: mMember, log: "Member updates merged"}, {et: "push", needID: true, flags: fNoTag | fNoDel | fText, srch: sPush, mrg: mPush, headSHA: true, log: "Push combined"}, {et: "push", flags: fDel | fNoTag, p1: "push:", s1: ":refs/heads/%", p2: "delete:", s2: ":branch:%", srch: sLikes, mrg: mDelete, title: "🗑️ Branch Deleted: ", log: "Branch deletions combined"}, {et: "push", et2: "delete", flags: fDel | fTag, p1: "push:", s1: ":refs/tags/%", p2: "delete:", s2: ":tag:%", srch: sLikes, mrg: mDelete, title: "🗑️ Tag Deleted: ", log: "Tag deletions combined"}, {et: "delete", flags: fDel | fNoTag, p1: "delete:", s1: ":branch:%", p2: "push:", s2: ":refs/heads/%", srch: sLikes, mrg: mDelete, title: "🗑️ Branch Deleted: ", log: "Branch deletions combined"}, {et: "create", flags: fTag, p1: "create:", s1: ":tag:%", srch: sTagLike, mrg: mTag, title: "🏷️ New Tag: ", log: "Tag creations combined"}, {et: "issue_comment", needID: true, action: "created", srch: sWin, mrg: mComment, title: "🌻 Comments on #", numKey: "issue", log: "Comments merged"}, {et: "pull_request_review_comment", needID: true, action: "created", srch: sWin, mrg: mComment, title: "💬 PR Comments on #", numKey: "pull_request", log: "PR comments merged"}}

func upsertRecord(ctx context.Context, rec *MessageRecord, lastSet string) error {
	_, err := DB.NewInsert().Model(rec).On("CONFLICT (github_id) DO UPDATE").Set("feishu_message_id = EXCLUDED.feishu_message_id").Set("content = EXCLUDED.content").Set("card_string = EXCLUDED.card_string").Set("event_id = EXCLUDED.event_id").Set("updated_at = NOW()").Set("head_sha = EXCLUDED.head_sha").Set(lastSet).Exec(ctx)
	return err
}

type msgQuery struct {
	cond, order string
	args        []any
}

func mq(ok bool, cond, order string, args ...any) msgQuery {
	return pick(ok, msgQuery{cond, order, args}, msgQuery{})
}
func queryFirstMsgID(ctx context.Context, qs []msgQuery) string {
	for _, q := range qs {
		if r := firstRecord(ctx, q.cond, q.order, q.args...); r != nil {
			return r.FeishuMessageID
		}
	}
	return ""
}

const condParentSHA, condRecentPush = "repo_name = ? AND event_type IN ('push', 'create') AND head_sha = ? AND record_type != 'deleted'", "repo_name = ? AND event_type IN ('push', 'create') AND record_type != 'deleted' AND updated_at > ?"
const condParentSHACut, condCommitSHACut = condParentSHA + " AND updated_at > ?", "repo_name = ? AND event_type = 'push' AND head_sha = ? AND record_type != 'deleted' AND updated_at > ?"
const condIDWindow, condIssueWindowOR = "github_id = ? AND updated_at > ?", "(github_id = ? OR github_id LIKE ?) OR (github_id = ?) AND (updated_at > ?)"

func replyCandidateQueries(eventType, githubID, repo, sha, action string, m map[string]any, detail EventDetail) []msgQuery {
	win, replyWin, prNum, discNum, issueNum := time.Now().Add(-getMergeWindow()), time.Now().Add(-getThreadReplyWindow()), workflowRunPRNumber(m), mapStr(m, "discussion", "number"), orStr(mapStr(m, "issue", "number"), mapStr(m, "pull_request", "number"))
	like, commitSHA, createQs := pick(ContainsAny(githubID, "pr:", "issue:", "comment:", "prcomment:", "prreview:", "prthread:"), "%:"+repo+":"+issueNum, "%:"+issueNum), mapStr(m, "comment", "commit_id"), []msgQuery{mq(sha != "" && repo != "", condParentSHA, "id ASC", repo, sha), mq(repo != "", condRecentPush, "id DESC", repo, win)}
	wfQs, interQs, allowInter := []msgQuery{mq(prNum != "", condIDWindow, "id ASC", "pr:"+repo+":"+prNum, replyWin), mq(sha != "" && repo != "", condParentSHA, "id ASC", repo, sha)}, []msgQuery{mq(sha != "", condParentSHACut, "id ASC", repo, sha, replyWin), mq(discNum != "", condIDWindow, "id ASC", "discussion:"+repo+":"+discNum, replyWin), mq(issueNum != "", condIssueWindowOR, "id ASC", "pr:"+repo+":"+issueNum, like, "issue:"+repo+":"+issueNum, replyWin), mq(commitSHA != "" && sha == "", condCommitSHACut, "id ASC", repo, commitSHA, replyWin)}, action != "opened" && interactionEvents[eventType]
	return pick(eventType == "create" && detail.IsTag, createQs, pick(eventType == "workflow_run", wfQs, pick(allowInter, interQs, nil)))
}
func prepareAvatarImages(ctx context.Context, urls []string) string {
	if len(urls) == 0 {
		return "done"
	}
	before := fetchImageCaches(ctx, urls)
	missing := uniqueNonEmpty(slices.DeleteFunc(append([]string(nil), urls...), func(u string) bool { return before[u].ImgKey != "" }))
	if len(missing) > 0 {
		uploadCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		var wg sync.WaitGroup
		for _, u := range missing {
			wg.Add(1)
			go func(u string) { defer wg.Done(); syncUploadImage(uploadCtx, u) }(u)
		}
		wg.Wait()
		cancel()
	}
	after, now := fetchImageCaches(ctx, urls), time.Now()
	for _, u := range urls {
		if c, ok := after[u]; !ok || now.Sub(c.UpdatedAt) > avatarCacheMaxAge {
			return "pending"
		}
	}
	return "done"
}
func baseMessageRecord(githubID, msgID, repo, ref, eventType, content, cardJSON string, eventID uint64, sha, sender, senderURL, avatarURL string) MessageRecord {
	return MessageRecord{GithubID: githubID, FeishuMessageID: msgID, ChatID: C.Feishu.ChatID, RepoName: repo, Ref: ref, EventType: eventType, Content: content, CardString: cardJSON, EventID: eventID, HeadSHA: sha, Sender: sender, SenderURL: senderURL, AvatarURL2: avatarURL}
}
func processWebhookEvent(event WebhookEvent) error {
	ctx, payload := context.Background(), []byte(event.Payload)
	githubEvent, err := parseWebhookPayload(event.EventType, payload)
	if err != nil || adminEventTypes[event.EventType] {
		return pick[error](err != nil, fmt.Errorf("failed to parse Webhook: %w", err), nil)
	}
	detail := ParseEvent(githubEvent, event.EventType)
	detail.EventTime = pick(detail.EventTime == "" && !event.CreatedAt.IsZero(), event.CreatedAt.Format(time.RFC3339), detail.EventTime)
	if detail.Skip {
		return nil
	}
	var m map[string]any
	_ = json.Unmarshal(payload, &m)
	repo, repoUrl, sender, senderUrl, avatarUrl := mapStr(m, "repository", "full_name"), mapStr(m, "repository", "html_url"), mapStr(m, "sender", "login"), mapStr(m, "sender", "html_url"), mapStr(m, "sender", "avatar_url")
	detail.RepoName, detail.RepoURL = repo, repoUrl
	ref, isCI := orStr(mapStr(m, "ref"), orStr(mapStr(m, "workflow_run", "head_branch"), mapStr(m, "workflow_job", "head_branch"))), (ciEventTypes[event.EventType])
	sender, senderUrl, avatarUrl = applyWorkflowTriggeringActor(m, sender, senderUrl, avatarUrl)
	botSender, isBot := configuredBotEventActor(m, sender, mapStr(m, "sender", "login"))
	if isBot && !botUserInteractionEvent(event.EventType) {
		slog.Info("Bot user event skipped", "sender", botSender, "event", event.EventType)
		return nil
	}
	sha, action := eventSHA(ctx, event.EventType, m, repo), mapStr(m, "action")
	githubID := webhookTrackingID(event.EventType, m, repo, ref, sha)
	if lockKey := webhookMergeLockKey(event.EventType, detail, repo); lockKey != "" {
		release, err := acquireEventLock(ctx, lockKey, 2*time.Minute)
		if err != nil {
			return err
		}
		defer release()
	}
	if shouldSkipAction(event.EventType, action) {
		return nil
	}
	if githubID != "" && shouldUpdateWithinMergeWindow(event.EventType, isCI) {
		merged, err := tryMergeWithExisting(ctx, mergeSearch{githubID: githubID, eventType: event.EventType, withinWindow: true}, func(_, _ *EventDetail) {}, "", event.ID, &detail, repo, repoUrl, sender, senderUrl, avatarUrl, "Existing card updated within merge window")
		if merged {
			return err
		}
	}
	s := &eventScope{ctx: ctx, event: event, m: m, detail: &detail, githubID: githubID, repo: repo, repoUrl: repoUrl, sender: sender, senderUrl: senderUrl, avatarUrl: avatarUrl, sha: sha, ref: ref, action: action}
	var previousWF *MessageRecord
	if event.EventType == "workflow_run" && githubID != "" {
		status, conclusion := extractCIStatus(m, event.EventType)
		setCIStatusForWorkflowRun(m, &detail, status, conclusion, ref)
		if rec := findMessageRecordByGithubID(ctx, githubID); rec != nil {
			return s.updateWFRun(rec, "", "Workflow run attempt updated", "failed to update workflow run message: %w")
		}
		previousWF = findPreviousWorkflowRunRecord(ctx, repo, workflowRunBaseID(m), githubID)
		if previousWF != nil && time.Since(previousWF.UpdatedAt) <= getMergeWindow() {
			return s.updateWFRun(previousWF, githubID, "Workflow rerun updated within merge window", "failed to update workflow rerun within merge window: %w")
		}
		condDo(previousWF != nil, func() {
			slog.Info("Workflow rerun outside merge window, creating new message", "old_github_id", previousWF.GithubID, "new_github_id", githubID, "attempt", (runAttempt(m, "workflow_run")))
		})
	}
	if event.EventType == "workflow_job" && githubID != "" {
		if wf := findWorkflowRunRecordForJob(ctx, repo, m); wf != nil {
			wfDetail, cardJSON, err := updateWorkflowRunRecordWithJob(ctx, wf, event, m, detail, repo, sender, senderUrl, avatarUrl, ref, sha)
			if err != nil {
				return err
			}
			rec := baseMessageRecord(githubID, wf.FeishuMessageID, repo, ref, event.EventType, jsonString(wfDetail), cardJSON, event.ID, sha, sender, senderUrl, avatarUrl)
			if err := upsertRecord(ctx, &rec, "parent_msg_id = EXCLUDED.parent_msg_id"); err != nil {
				slog.Error("Failed to upsert workflow job record", "github_id", githubID, "error", err)
			}
			slog.Info("Workflow job updated workflow card", "github_id", githubID, "workflow", wf.GithubID)
			return nil
		}
		if event.RescheduleCount < 5 {
			retryAt := nextWorkflowJobRetryAt(time.Now())
			slog.Info("Rescheduling workflow job, waiting for workflow_run", "github_id", githubID, "run_id", mapStr(m, "workflow_job", "run_id"), "reschedule", event.RescheduleCount+1, "retry_at", retryAt)
			if _, err := DB.NewUpdate().Model(&event).Set("status = ?", "pending").Set("reschedule_count = reschedule_count + 1").Set("updated_at = ?", retryAt).WherePK().Exec(ctx); err != nil {
				return fmt.Errorf("failed to reschedule workflow job: %w", err)
			}
			return nil
		}
		detail.CIStatuses = []CIStatus{workflowJobStatus(m, detail, ref)}
	}
	if rec := firstRecord(ctx, pick(isCI && githubID != "", "github_id = ?", ""), "id DESC", githubID); rec != nil {
		status, conclusion := extractCIStatus(m, event.EventType)
		condDo(conclusion != "", func() { resetWorkflowTimeoutNotification(ctx, rec) })
		maybeSendWorkflowTimeoutNotification(ctx, rec, status, conclusion, detail.Title)
		isJob, outDetail := event.EventType == "workflow_job", detail
		condDo(isJob, func() {
			outDetail = parseDetailJSON(rec.Content)
			outDetail.CIStatuses = upsertCIStatus(outDetail.CIStatuses, workflowJobStatus(m, detail, ref))
		})
		card := buildCard5s(ctx, repo, sender, senderUrl, avatarUrl, outDetail)
		oldParent, err := deliverCard(card, rec, pick(isJob, "failed to send standalone workflow job card: %w", "failed to send standalone CI card: %w"), "failed to update message: %w")
		if err != nil {
			return err
		}
		if _, err := DB.NewUpdate().Model(rec).Set("content = ?", jsonString(outDetail)).Set("card_string = ?", card.String()).Set("updated_at = ?", time.Now()).Set("feishu_message_id = ?", rec.FeishuMessageID).Set("parent_msg_id = ?", rec.ParentMsgID).WherePK().Exec(ctx); err != nil {
			return err
		}
		clearParentIfNeeded(ctx, oldParent)
		slog.Info(pick(isJob, "Workflow job appended", "Workflow card updated"), "github_id", githubID, pick(isJob, "job", "event_type"), pick(isJob, mapStr(m, "workflow_job", "name"), event.EventType))
		return nil
	}
	if merged, err := s.applyRules(eventMergeRules[:5]); merged {
		return err
	}
	if detectPRMerge(ctx, event, m, &detail, repo, repoUrl, sender, senderUrl, avatarUrl, sha) {
		return nil
	}
	if merged, err := s.applyRules(eventMergeRules[5:]); merged {
		return err
	}
	parentID := queryFirstMsgID(ctx, replyCandidateQueries(event.EventType, githubID, repo, sha, action, m, detail))
	if isBot && parentID == "" {
		slog.Info("Bot user event skipped: no parent message found", "sender", botSender, "event", event.EventType)
		return nil
	}
	imageStatus, card := prepareAvatarImages(ctx, avatarList(detail.AuthorAvatars, avatarUrl)), BuildCard(ctx, repo, sender, senderUrl, avatarUrl, detail)
	msgID, err := pick(parentID != "", func() (string, error) { return ReplyToMessage(parentID, card) }, func() (string, error) { return SendToChat("", card) })()
	if err != nil {
		return err
	}
	condDo(msgID != "" && detail.ExtraReply != "", func() { replyExtra(msgID, detail.ExtraReply) })
	condDo(githubID != "" && msgID != "", func() { saveWebhookRecord(s, msgID, card.String(), imageStatus, isCI, previousWF) })
	return nil
}
func saveWebhookRecord(s *eventScope, msgID, cardJSON, imageStatus string, isCI bool, previousWF *MessageRecord) {
	status, conclusion := extractCIStatus(s.m, s.event.EventType)
	startedAt, headSHA := pick(isCI && status == "in_progress" && conclusion == "", nextWorkflowStartedAt(time.Time{}, true, s.m, status, conclusion), time.Time{}), pick(s.event.EventType == "push" || s.event.EventType == "create" || isCI, s.sha, "")
	condDo(s.event.EventType == "push" || s.event.EventType == "create", func() {
		slog.Info("Storing head_sha for event", "event_type", s.event.EventType, "head_sha", s.sha, "repo", s.repo)
	})
	rec := baseMessageRecord(s.githubID, msgID, s.repo, s.ref, s.event.EventType, jsonString(s.detail), cardJSON, s.event.ID, headSHA, s.sender, s.senderUrl, s.avatarUrl)
	rec.ImageStatus, rec.AvatarURL, rec.WorkflowStartedAt, rec.RecordType = imageStatus, s.avatarUrl, startedAt, pick(s.detail.IsDeleted, "deleted", "normal")
	if err := upsertRecord(s.ctx, &rec, "record_type = EXCLUDED.record_type"); err != nil {
		slog.Error("Failed to insert/update message record", "github_id", s.githubID, "error", err)
	}
	condDo(s.event.EventType == "workflow_run" && previousWF != nil && previousWF.FeishuMessageID != msgID, func() {
		tryMarkPreviousWorkflowRunRerun(s.ctx, previousWF, s.m, s.repo, s.repoUrl, s.sender, s.senderUrl, s.avatarUrl)
	})
	tagName := strings.TrimPrefix(s.ref, "refs/tags/")
	condDo(s.event.EventType == "push" && s.detail.IsTag && s.sha != "" && tagName != s.ref, func() {
		_, _ = DB.NewUpdate().Model((*MessageRecord)(nil)).Set("head_sha = ?", s.sha).Where("repo_name = ?", s.repo).Where("event_type = ?", "create").Where("ref = ?", tagName).Where("head_sha = ''").Exec(s.ctx)
	})
}
func imageRefreshWorker() {
	slog.Info("Image refresh worker started")
	for {
		var records []MessageRecord
		err := DB.NewSelect().Model(&records).Where("image_status = ?", "pending").Order("id ASC").Limit(20).Scan(context.Background())
		if err != nil || len(records) == 0 {
			_ = sleepWithContext(context.Background(), 5*time.Second)
			continue
		}
		var wg sync.WaitGroup
		tick := time.NewTimer(100 * time.Millisecond)
		for _, record := range records {
			wg.Add(1)
			go func(r MessageRecord) { defer wg.Done(); refreshOneImage(r) }(record)
			<-tick.C
			tick.Reset(100 * time.Millisecond)
		}
		tick.Stop()
		wg.Wait()
	}
}
func markImageDone(record *MessageRecord, cardJSON string) {
	_, _ = condSet(DB.NewUpdate().Model(record).Set("image_status = ?", "done"), cardJSON != "", "card_string = ?", cardJSON).WherePK().Exec(context.Background())
}
func refreshOneImage(record MessageRecord) {
	detail := parseDetailJSON(record.Content)
	avatars := avatarList(detail.AuthorAvatars, record.AvatarURL)
	if len(avatars) == 0 {
		markImageDone(&record, "")
		return
	}
	allUploaded := true
	for _, avatarURL := range avatars {
		if strings.HasSuffix(avatarURL, "github.com/Copilot.png") {
			slog.Info("Image refresh: skipping known unavailable avatar", "url", avatarURL)
			continue
		}
		uploaded := false
		for attempt := 0; attempt < 10; attempt++ {
			condDo(attempt > 0, func() {
				backoff := time.Duration(attempt*attempt) * 3 * time.Second
				slog.Info("Image refresh: retrying avatar upload", "url", avatarURL, "attempt", attempt+1, "backoff", backoff)
				_ = sleepWithContext(context.Background(), backoff)
			})
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			imgKey := syncUploadImage(ctx, avatarURL)
			cancel()
			if imgKey != "" {
				slog.Info("Image refresh: avatar uploaded", "url", avatarURL, "img_key", imgKey)
				uploaded = true
				break
			}
			slog.Warn("Image refresh: avatar upload failed", "url", avatarURL, "attempt", attempt+1)
		}
		condDo(!uploaded, func() {
			slog.Error("Image refresh: giving up on avatar after 10 attempts", "url", avatarURL)
			allUploaded = false
		})
	}
	if !allUploaded {
		return
	}
	var event WebhookEvent
	if err := DB.NewSelect().Model(&event).Where("id = ?", record.EventID).Scan(context.Background()); err != nil {
		slog.Error("Image refresh: failed to find original event", "event_id", record.EventID, "error", err)
		return
	}
	var m map[string]any
	_ = json.Unmarshal([]byte(event.Payload), &m)
	detail.RepoURL = orStr(detail.RepoURL, mapStr(m, "repository", "html_url"))
	newCard := buildCard5s(context.Background(), record.RepoName, mapStr(m, "sender", "login"), mapStr(m, "sender", "html_url"), record.AvatarURL, detail)
	cardJSON := newCard.String()
	if cardJSON == record.CardString {
		markImageDone(&record, "")
		slog.Debug("Image refresh: card unchanged, skipping update", "message_id", record.FeishuMessageID)
		return
	}
	if err := UpdateMessage(record.FeishuMessageID, newCard); err != nil {
		slog.Error("Image refresh: failed to update message card", "message_id", record.FeishuMessageID, "error", err)
		condDo(isMessageUpdateExpired(err), func() { markImageDone(&record, "") })
		return
	}
	markImageDone(&record, cardJSON)
	slog.Info("Image refresh successful, avatars updated", "message_id", record.FeishuMessageID, "avatar_count", len(avatars))
}
