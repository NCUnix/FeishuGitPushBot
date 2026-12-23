package bot

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/google/go-github/v84/github"
	"github.com/kyokomi/emoji/v2"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

type EventDetail struct {
	Title         string     `json:"title"`
	Text          string     `json:"text"`
	URL           string     `json:"url"`
	Ref           string     `json:"ref"`
	RefName       string     `json:"ref_name"`
	RefURL        string     `json:"ref_url"`
	ReplyToTitle  string     `json:"reply_to_title"`
	FoldableBody  string     `json:"foldable_body"`
	Skip          bool       `json:"skip"`
	SHA           string     `json:"sha"`
	FullSHA       string     `json:"full_sha"`
	IsTag         bool       `json:"is_tag"`
	IsDeleted     bool       `json:"is_deleted"`
	AuthorAvatars []string   `json:"author_avatars"`
	AuthorLogins  []string   `json:"author_logins"`
	Action        string     `json:"action"`
	ExtraReply    string     `json:"extra_reply"`
	EventTime     string     `json:"event_time"`
	RepoName      string     `json:"repo_name"`
	RepoURL       string     `json:"repo_url"`
	Notice        string     `json:"notice,omitempty"`
	CIStatuses    []CIStatus `json:"ci_statuses,omitempty"`
	EventTimeEnd  string     `json:"event_time_end,omitempty"`
	EventCount    int        `json:"event_count,omitempty"`
	CommitCount   int        `json:"commit_count,omitempty"`
}
type CIStatus struct {
	WorkflowName string `json:"workflow_name"`
	Status       string `json:"status"`
	Conclusion   string `json:"conclusion"`
	RunID        int64  `json:"run_id"`
	Ref          string `json:"ref"`
	Duration     string `json:"duration"`
	UpdatedAt    string `json:"updated_at"`
	JobName      string `json:"job_name,omitempty"`
	ParentRunID  int64  `json:"parent_run_id,omitempty"`
}

const pushGroupSeparator = "\n---\n"

func skipDetail(d EventDetail) EventDetail { d.Skip = true; return d }
func tsStr(a github.Timestamp) string      { return boolStr(a.IsZero(), "", a.Time.Format(time.RFC3339)) }
func sha7(s string) string                 { return s[:min(7, len(s))] }
func orDefault(v, s string) string         { return boolStr(v == "", s, v) }
func boolStr(b bool, s, a string) string   { return pick(b, s, a) }
func joinNonEmpty(a string, b ...string) string {
	out := make([]string, 0, len(b))
	for _, p := range b {
		out = appendIf(out, p != "", p)
	}
	return strings.Join(out, a)
}
func boldCode(s, b string) string { return boolStr(b == "", "", "**"+s+":** `"+b+"`") }
func setSenderAuthor(d *EventDetail, u *github.User) {
	d.AuthorLogins, d.AuthorAvatars = pick(u != nil, []string{u.GetLogin()}, d.AuthorLogins), pick(u != nil, []string{u.GetAvatarURL()}, d.AuthorAvatars)
}
func addByLine(d *EventDetail, a []string, u *github.User) []string {
	a, d.AuthorLogins, d.AuthorAvatars = appendIf(a, u != nil && u.GetLogin() != "", "By: **"+u.GetLogin()+"**"), pick(u != nil && u.GetLogin() != "", []string{u.GetLogin()}, d.AuthorLogins), pick(u != nil && u.GetLogin() != "", []string{u.GetAvatarURL()}, d.AuthorAvatars)
	return a
}
func setBoldMarkdown(d *EventDetail, a, b string) {
	text, fold := ProcessGithubMarkdown(b)
	d.FoldableBody, d.Text = fold, boolStr(text == "", a, a+"\n"+text)
}
func editedBody(a, b string, c *github.EditChange) string {
	if a == "edited" && c != nil && c.Body != nil && c.Body.From != nil {
		return GetDiffOnlyAdded(*c.Body.From, b)
	}
	return b
}
func ciDurationPart(a string, b, c github.Timestamp) string {
	ok := a != "" && !b.IsZero() && !c.IsZero()
	return pick(ok, " in "+FormatDuration(c.Time.Sub(b.Time)), "")
}
func iconFor(s string, m map[string]string, b string) string { return orDefault(m[b], s) }
func senderByText(s *github.User, b string) string {
	return boolStr(s != nil && s.GetLogin() != b, "\nBy: **"+s.GetLogin()+"**", "")
}
func appendSenderPair(d *EventDetail, u *github.User, a string) {
	d.AuthorLogins, d.AuthorAvatars = appendIf(d.AuthorLogins, u != nil && u.GetLogin() != a, u.GetLogin()), appendIf(d.AuthorAvatars, u != nil && u.GetLogin() != a, u.GetAvatarURL())
}

var sevIconMap = map[string]string{"critical": "🔴", "high": "🟠", "medium": "🟡", "low": "🟢"}
var csSevIconMap = map[string]string{"error": "🔴", "warning": "🟡", "note": "🔵"}
var stateIconMap = map[string]string{"success": "✅", "failure": "❌", "error": "❌", "pending": "⏳"}
var prTitleMap = map[string]string{"opened": "🥕 New PullRequest", "reopened": "🥕 PullRequest reopened", "labeled": "🏷️ PR Labeled", "unlabeled": "🏷️ PR Unlabeled"}
var issTitleMap = map[string]string{"opened": "🍄 New Issue", "edited": "🍄 Issue edited", "closed": "🍄 Issue closed"}
var discTitleMap = map[string]string{"created": "💬 New Discussion", "answered": "✅ Discussion Answered", "closed": "💬 Discussion Closed"}
var relTitleMap = map[string]string{"published": "🚀 Release Published: ", "unpublished": "🚫 Release Unpublished: ", "created": "📝 Release Created: ", "edited": "✏️ Release Edited: ", "deleted": "🗑️ Release Deleted: ", "prereleased": "🧪 Pre-release: ", "released": "🏆 Release: "}

func pushAuthorPart(c *github.HeadCommit, co []AuthorInfo, multi bool) string {
	name := orDefault(c.GetAuthor().GetName(), c.GetAuthor().GetLogin())
	list := appendIf(nil, name != "", boolStr(c.GetAuthor().GetLogin() != "", "["+name+"](https://github.com/"+c.GetAuthor().GetLogin()+")", name))
	for _, ca := range co {
		list = append(list, boolStr(ca.Login != "", "["+ca.Name+"](https://github.com/"+ca.Login+")", ca.Name))
	}
	if !multi || len(list) == 0 {
		return ""
	}
	return " (" + strings.Join(list, ", ") + ")"
}
func doneD(d EventDetail, a bool, b, c, e, u, g string) EventDetail {
	v := d
	v.Title, v.Text, v.Action, v.URL, v.EventTime = b, c, e, u, g
	return (pick(a, v, skipDetail(d)))
}
func mdD(d EventDetail, a bool, b, c, e, g, u, h string) EventDetail {
	v := d
	v.Title, v.Action, v.URL, v.EventTime = b, g, u, h
	setBoldMarkdown(&v, c, e)
	return (pick(a, v, skipDetail(d)))
}

func uniqAdd[K comparable, V any](seen map[K]bool, dst []V, k K, valid bool, v V) []V {
	c := valid && !seen[k]
	setMapIf(seen, c, k, true)
	return appendIf(dst, c, v)
}
func setMapIf[K comparable, V any](m map[K]V, c bool, k K, v V) {
	if c {
		m[k] = v
	}
}
func parsePushDetail(d EventDetail, e *github.PushEvent, a string) EventDetail {
	ref := e.GetRef()
	isTag, isHead := strings.HasPrefix(ref, "refs/tags/"), strings.HasPrefix(ref, "refs/heads/")
	refShort, repoURL := boolStr(isTag, strings.TrimPrefix(ref, "refs/tags/"), strings.TrimPrefix(ref, "refs/heads/")), e.GetRepo().GetHTMLURL()
	d.IsTag, d.RefName, d.RefURL, d.Title, d.URL = isTag, boolStr(isTag || isHead, refShort, ""), boolStr(isTag, repoURL+"/releases/tag/"+refShort, boolStr(isHead, repoURL+"/tree/"+refShort, "")), boolStr(isTag, "🏷️ Tag: "+refShort, boolStr(isHead, "🍏 New commits", d.Title)), boolStr(isTag, repoURL+"/releases/tag/"+refShort, "")
	if len(e.Commits) > 0 {
		avatarMap, coLists := make(map[string]string, len(e.Commits)), make([][]AuthorInfo, len(e.Commits))
		for i, c := range e.Commits {
			login, co := orDefault(c.GetAuthor().GetLogin(), c.GetCommitter().GetLogin()), parseCoAuthors(c.GetMessage())
			coLists[i] = co
			setMapIf(avatarMap, login != "", login, "https://avatars.githubusercontent.com/"+login)
			for _, ca := range co {
				setMapIf(avatarMap, ca.Avatar != "", orDefault(ca.Login, ca.Name), ca.Avatar)
			}
		}
		multiAuthor := len(avatarMap) > 1
		for login, url := range avatarMap {
			d.AuthorAvatars, d.AuthorLogins = append(d.AuthorAvatars, url), append(d.AuthorLogins, login)
		}
		lines := make([]string, len(e.Commits))
		for i, c := range e.Commits {
			msg, short, u := ProcessCommitMessage(SafeText(c.GetMessage(), 5000), repoURL), sha7(c.GetID()), c.GetURL()
			lines[i] = boolStr(i%2 != 0, "🔹", "🔸") + " " + msg + boolStr(short != "" && u != "", " (["+short+"]("+u+"))", "") + pushAuthorPart(c, coLists[i], multiAuthor)
		}
		d.Text, d.CommitCount = strings.Join(lines, "<br>"), len(e.Commits)
	}
	if len(e.Commits) == 0 {
		d.Title, d.IsDeleted, d.Text = pick(e.GetDeleted(), boolStr(isTag, "🗑️ Tag Deleted: ", "🗑️ Branch Deleted: ")+e.GetRepo().GetName(), pick(e.GetCreated(), boolStr(isTag, "🏷️ New Tag: ", "🆕 New Branch: ")+refShort, pick(isTag, "🏷️ Tag: "+refShort, d.Title))), pick(e.GetDeleted(), true, d.IsDeleted), pick(e.GetDeleted(), refShort, pick(e.GetCreated(), boolStr(isTag, "🏷️ "+refShort, ""), d.Text))
	}
	hc1 := e.GetHeadCommit()
	d.URL, d.FullSHA, d.SHA, d.EventTime, d.Action = pick(hc1 != nil, hc1.GetURL(), d.URL), pick(hc1 != nil, hc1.GetID(), d.FullSHA), pick(hc1 != nil, sha7(hc1.GetID()), d.SHA), pick(hc1 != nil, tsStr(hc1.GetTimestamp()), d.EventTime), "push"
	return d
}
func addStrs(dst []string, ss ...string) []string {
	for _, s := range ss {
		dst = appendIf(dst, s != "", s)
	}
	return dst
}
func parsePATDetail(d EventDetail, e *github.PersonalAccessTokenRequestEvent) EventDetail {
	req, v := e.GetPersonalAccessTokenRequest(), d
	action := e.GetAction()
	owner, org, snd := req.GetOwner(), e.GetOrg(), e.GetSender()
	ohas, ohasOrg, shas := owner.GetLogin() != "", org.GetLogin() != "", snd.GetLogin() != ""
	exp, lines := req.GetTokenExpiresAt(), []string{"Action: **" + action + "**"}
	lines = addStrs(lines, boolStr(req.GetID() != 0, "Request ID: `"+(strconv.FormatInt(req.GetID(), 10))+"`", ""), boolStr(ohas, "Owner: **"+owner.GetLogin()+"**", ""), boolStr(ohasOrg, "Organization: **"+org.GetLogin()+"**", ""), boolStr(shas, "By: **"+snd.GetLogin()+"**", ""), boolStr(req.GetRepositorySelection() != "", "Repository selection: **"+req.GetRepositorySelection()+"**", ""), boolStr(req.GetRepositoryCount() > 0, "Repository count: **"+(strconv.FormatInt(req.GetRepositoryCount(), 10))+"**", ""), boolStr(!exp.IsZero(), "Token expires: **"+exp.Format(time.RFC3339)+"**", ""), boolStr(req.GetTokenExpired(), "Token expired: **true**", ""))
	pl := formatPersonalAccessTokenPermissions(req.GetPermissionsResult())
	lines = appSlice(appendIf(lines, len(pl) > 0, "Permissions:"), len(pl) > 0, pl)
	v.URL = orDefault(pick(ohas, owner.GetHTMLURL(), v.URL), org.GetHTMLURL())
	v.AuthorLogins, v.AuthorAvatars = appendIf(appSlice(v.AuthorLogins, ohas, pick(owner != nil, []string{owner.GetLogin()}, nil)), shas, snd.GetLogin()), appendIf(appSlice(v.AuthorAvatars, ohas, pick(owner != nil, []string{owner.GetAvatarURL()}, nil)), shas, snd.GetAvatarURL())
	v.Title, v.Action, v.Text, v.EventTime = "🔑 Personal Access Token Request "+titleCase(action), action, strings.Join(lines, "\n"), tsStr(req.GetCreatedAt())
	return (pick(req != nil, v, skipDetail(d)))
}
func parseReleaseDetail(d EventDetail, e *github.ReleaseEvent) EventDetail {
	release, v := e.GetRelease(), d
	tag, author := release.GetTagName(), release.GetAuthor()
	text, _ := ProcessGithubMarkdown(release.GetBody())
	lines := addStrs(nil, boolStr(tag != "", "**Tag:** `"+tag+"`", ""), boolStr(author != nil, "**Author:** ["+author.GetLogin()+"](https://github.com/"+author.GetLogin()+")", ""))
	lines = appSlice(lines, release.GetBody() != "" && text != "", []string{"---", "**Release Notes:**", text})
	v.Action, v.URL, v.Title = e.GetAction(), release.GetHTMLURL(), pick(relTitleMap[e.GetAction()] != "", relTitleMap[e.GetAction()]+release.GetName(), "📦 Release "+e.GetAction()+": "+release.GetName())
	v.RefName, v.RefURL = orDefault(tag, v.RefName), pick(tag != "" && e.GetRepo() != nil, e.GetRepo().GetHTMLURL()+"/releases/tag/"+tag, v.RefURL)
	v.AuthorLogins, v.AuthorAvatars = pick(author != nil, []string{author.GetLogin()}, v.AuthorLogins), pick(author != nil, []string{author.GetAvatarURL()}, v.AuthorAvatars)
	v.Text, v.EventTime = strings.Join(lines, "\n"), tsStr(release.GetCreatedAt())
	return (pick(release != nil, v, skipDetail(d)))
}
func parseRepoAdvisoryMap(d EventDetail, e map[string]any) EventDetail {
	ra, snd := func(k string) string {
		return ext(e, "repository_advisory", k)
	}, ext(e, "sender", "login")
	lines := addStrs(nil, boolStr(ext(e, "repository", "full_name") != "", "Repository: **"+ext(e, "repository", "full_name")+"**", ""), boolStr(ra("ghsa_id") != "", "GHSA: `"+ra("ghsa_id")+"`", ""), boolStr(ra("severity") != "", "Severity: **"+ra("severity")+"**", ""), boolStr(ra("summary") != "", "Summary: **"+ra("summary")+"**", ""), boolStr(snd != "", "By: **"+snd+"**", ""))
	d.AuthorLogins, d.AuthorAvatars = pick(snd != "", []string{snd}, d.AuthorLogins), pick(snd != "" && ext(e, "sender", "avatar_url") != "", []string{ext(e, "sender", "avatar_url")}, d.AuthorAvatars)
	d.Title, d.Action, d.Text, d.URL = "🛡️ Repository Advisory "+titleCase(ext(e, "action")), ext(e, "action"), strings.Join(lines, "\n"), orDefault(ra("html_url"), ext(e, "repository", "html_url"))
	return d
}
func ParseEvent(g any, h string) EventDetail {
	d := EventDetail{Title: "🔔 GitHub Event: " + h}
	switch e := g.(type) {
	case *github.PushEvent:
		return parsePushDetail(d, e, h)
	case *github.PullRequestEvent:
		pr, v, act := e.GetPullRequest(), d, e.GetAction()
		tx, f := ProcessGithubMarkdown(pr.GetBody())
		v.Action, v.Title = act, pick(act == "closed", boolStr(pr.GetMerged(), "🥕 PullRequest merged", "🥕 PullRequest closed"), orDefault(prTitleMap[act], "📦 PR "+act))
		v.FoldableBody, v.Text = pick(act == "labeled" || act == "unlabeled", v.FoldableBody, f), pick(act == "labeled" || act == "unlabeled", pr.GetTitle()+"\n\nLabel: `"+e.GetLabel().GetName()+"`", boolStr(tx == "", pr.GetTitle(), pr.GetTitle()+"\n"+tx))
		v.RefName, v.RefURL, v.URL, v.EventTime = pr.GetHead().GetRef()+pick(pr.GetBase() != nil, boolStr(pr.GetHead().GetRef() != "", " ➔ ", "")+pr.GetBase().GetRef(), ""), pick(pr.GetHead() != nil && pr.GetHead().GetRepo() != nil, pr.GetHead().GetRepo().GetHTMLURL()+"/tree/"+pr.GetHead().GetRef(), v.RefURL), pr.GetHTMLURL(), tsStr(pr.GetCreatedAt())
		return (pick(pr != nil, v, skipDetail(d)))
	case *github.IssuesEvent:
		return mdD(d, e.GetIssue() != nil, orDefault(issTitleMap[e.GetAction()], "🍄 Issue "+e.GetAction()), "**"+e.GetIssue().GetTitle()+"**", e.GetIssue().GetBody(), e.GetAction(), e.GetIssue().GetHTMLURL(), tsStr(e.GetIssue().GetCreatedAt()))
	case *github.IssueCommentEvent:
		return mdD(d, e.GetIssue() != nil && e.GetComment() != nil, "🌻 Comment "+e.GetAction(), "**"+e.GetIssue().GetTitle()+"**", editedBody(e.GetAction(), e.GetComment().GetBody(), e.GetChanges()), e.GetAction(), e.GetComment().GetHTMLURL(), tsStr(e.GetComment().GetCreatedAt()))
	case *github.PullRequestReviewCommentEvent:
		return mdD(d, e.GetPullRequest() != nil && e.GetComment() != nil, "💬 PR Comment "+e.GetAction(), "**"+e.GetPullRequest().GetTitle()+"**", editedBody(e.GetAction(), e.GetComment().GetBody(), e.GetChanges()), e.GetAction(), e.GetComment().GetHTMLURL(), tsStr(e.GetComment().GetCreatedAt()))
	case *github.PullRequestReviewEvent:
		return mdD(d, e.GetPullRequest() != nil && e.GetReview() != nil, "🧐 PR Review "+e.GetAction(), "**"+e.GetPullRequest().GetTitle()+"**", e.GetReview().GetBody(), e.GetAction(), e.GetReview().GetHTMLURL(), tsStr(e.GetReview().GetSubmittedAt()))
	case *github.WorkflowRunEvent:
		wr, v := e.GetWorkflowRun(), d
		icon, verb := ciStateDisplay(orDefault(wr.GetStatus(), e.GetAction()), wr.GetConclusion())
		v.RefURL, v.SHA, v.FullSHA, v.RefName, v.Title, v.URL, v.EventTime, v.Text = boolStr(e.GetRepo().GetHTMLURL() != "" && wr.GetHeadBranch() != "", e.GetRepo().GetHTMLURL()+"/tree/"+wr.GetHeadBranch(), ""), sha7(wr.GetHeadSHA()), wr.GetHeadSHA(), wr.GetHeadBranch(), icon+" Workflow "+titleCase(verb)+": "+wr.GetName()+boolStr(wr.GetRunAttempt() > 1, " (attempt #"+strconv.Itoa(wr.GetRunAttempt())+")", ""), wr.GetHTMLURL(), tsStr(wr.GetCreatedAt()), icon+" **"+wr.GetName()+"** workflow run "+verb+ciDurationPart(wr.GetConclusion(), wr.GetRunStartedAt(), wr.GetUpdatedAt())+boolStr(wr.GetRunAttempt() > 1, " (attempt #"+strconv.Itoa(wr.GetRunAttempt())+")", "")
		return (pick(wr != nil, v, skipDetail(d)))
	case *github.WorkflowJobEvent:
		wj, v := e.GetWorkflowJob(), d
		icon, verb := ciStateDisplay(wj.GetStatus(), wj.GetConclusion())
		v.SHA, v.RefName, v.RefURL, v.Title, v.URL, v.EventTime, v.Text = sha7(wj.GetHeadSHA()), wj.GetHeadBranch(), boolStr(e.GetRepo().GetHTMLURL() != "" && wj.GetHeadBranch() != "", e.GetRepo().GetHTMLURL()+"/tree/"+wj.GetHeadBranch(), ""), icon+" Job "+titleCase(verb)+": "+wj.GetName(), wj.GetHTMLURL(), tsStr(wj.GetCreatedAt()), icon+" job **"+boolStr(wj.GetWorkflowName() != "", wj.GetWorkflowName()+" / "+wj.GetName(), wj.GetName())+"** "+verb+ciDurationPart(wj.GetConclusion(), wj.GetStartedAt(), wj.GetCompletedAt())
		return (pick(wj != nil, v, skipDetail(d)))
	case *github.CheckRunEvent:
		cr, v := e.GetCheckRun(), d
		icon, verb := ciStateDisplay(cr.GetStatus(), cr.GetConclusion())
		v.SHA, v.Title, v.Text, v.URL, v.RefName = sha7(cr.GetHeadSHA()), icon+" Check: "+cr.GetName(), icon+" check **"+cr.GetName()+"** "+verb, cr.GetHTMLURL(), cr.GetCheckSuite().GetHeadBranch()
		return (pick(cr != nil, v, skipDetail(d)))
	case *github.CheckSuiteEvent:
		cs, v := e.GetCheckSuite(), d
		icon, verb := ciStateDisplay(cs.GetStatus(), cs.GetConclusion())
		v.SHA, v.Title, v.Text, v.RefName, v.EventTime = sha7(cs.GetHeadSHA()), icon+" Check Suite "+titleCase(verb), icon+" check suite "+verb, cs.GetHeadBranch(), tsStr(cs.GetCreatedAt())
		return (pick(cs != nil, v, skipDetail(d)))
	case *github.WatchEvent:
		return doneD(d, true, "⭐ New Star!", "Your repository has a new follower.", "", "", "")
	case *github.StarEvent:
		return doneD(d, true, boolStr(e.GetAction() == "deleted", "💔 Star Removed", "⭐ New Star!"), "", "", "", "")
	case *github.ForkEvent:
		return doneD(d, e.GetForkee() != nil, "🍴 Repository Forked", "Repository forked to ["+e.GetForkee().GetFullName()+"]("+e.GetForkee().GetHTMLURL()+")", "", "", tsStr(e.GetForkee().GetCreatedAt()))
	case *github.GollumEvent:
		var pages []string
		for _, p := range e.Pages {
			pages = append(pages, "• ["+p.GetTitle()+"]("+p.GetHTMLURL()+") ("+p.GetAction()+")")
		}
		d.Title, d.Text = "📖 Wiki Updated", strings.Join(pages, "\n")
	case *github.CreateEvent, *github.DeleteEvent:
		return skipDetail(d)
	case *github.PublicEvent:
		return doneD(d, true, "🔓 Repository Made Public", "This repository is now visible to everyone.", "", "", "")
	case *github.RepositoryEvent:
		d.EventTime, d.Action, d.Skip, d.Title, d.Text = tsStr(e.GetRepo().GetCreatedAt()), e.GetAction(), e.GetAction() == "publicized" || (e.GetAction() != "privatized" && e.GetAction() != "deleted" && e.GetAction() != "renamed"), orDefault(map[string]string{"privatized": "🔒 Repository Made Private", "deleted": "🗑️ Repository Deleted", "renamed": "📝 Repository Renamed"}[e.GetAction()], d.Title), boolStr(e.GetAction() == "renamed" && e.GetRepo() != nil, "Renamed to **"+e.GetRepo().GetFullName()+"**", "")
	case *github.DeployKeyEvent:
		key, repo, v := e.GetKey(), e.GetRepo(), d
		lines := addByLine(&v, appendIf([]string{"Repository: **" + repo.GetFullName() + "**", "Key: **" + key.GetTitle() + "**", "Key ID: `" + (strconv.FormatInt(key.GetID(), 10)) + "`", "Access: **" + boolStr(key.GetReadOnly(), "read-only", "read/write") + "**"}, key.GetAddedBy() != "", "Added by: **"+key.GetAddedBy()+"**"), e.GetSender())
		v.Title, v.Action, v.Text, v.URL, v.EventTime = "🔐 Deploy Key "+titleCase(e.GetAction())+": "+key.GetTitle(), e.GetAction(), strings.Join(lines, "\n"), repo.GetHTMLURL(), tsStr(key.GetCreatedAt())
		return (pick(key != nil && repo != nil, v, skipDetail(d)))
	case *github.OrganizationEvent:
		org, m, v := e.GetOrganization(), e.GetMembership(), d
		login := orDefault(m.GetUser().GetLogin(), "Someone")
		v.Title, v.Action, v.URL, v.Text, v.AuthorLogins, v.AuthorAvatars, v.EventTime = "🏢 Org "+org.GetLogin()+": "+e.GetAction(), e.GetAction(), org.GetHTMLURL(), "Action: **"+e.GetAction()+"**\nMember: **"+login+"**"+senderByText(e.GetSender(), login), pick(login != "****", []string{login}, v.AuthorLogins), pick(login != "****", []string{m.GetUser().GetAvatarURL()}, v.AuthorAvatars), tsStr(org.GetCreatedAt())
		appendSenderPair(&v, e.GetSender(), login)
		return (pick(org != nil && m != nil && m.GetUser() != nil, v, skipDetail(d)))
	case *github.OrgBlockEvent:
		u, org, v := e.GetBlockedUser(), e.GetOrganization(), d
		v.Title, v.Action, v.Text, v.URL = "🚫 Org User "+titleCase(e.GetAction())+": "+u.GetLogin(), e.GetAction(), strings.Join(addByLine(&v, []string{"Organization: **" + org.GetLogin() + "**", "User: **" + u.GetLogin() + "**", "Action: **" + e.GetAction() + "**"}, e.GetSender()), "\n"), u.GetHTMLURL()
		return (pick(u != nil && org != nil, v, skipDetail(d)))
	case *github.PersonalAccessTokenRequestEvent:
		return parsePATDetail(d, e)
	case *github.TeamEvent:
		team, repo, v := e.GetTeam(), e.GetRepo(), d
		sl, su := teamEventSender(e.GetSender())
		v.Action, v.Title, v.URL, v.Text = e.GetAction(), pick(repo != nil, formatTeamAccessEventTitle(e.GetAction(), e.GetChanges()), "👥 Team "+team.GetName()+": "+e.GetAction()), pick(repo != nil, repoSettingsAccessURL(repo.GetHTMLURL()), team.GetHTMLURL()), pick(repo != nil, formatTeamAccessOperationLine(e.GetAction(), team.GetName(), team.GetHTMLURL(), sl, su, formatTeamAccessChangeDetails(team, e.GetChanges())), "Action: **"+e.GetAction()+"**\nTeam: **"+team.GetName()+"**")
		v.AuthorLogins, v.AuthorAvatars = pick(repo != nil && e.GetSender() != nil, []string{e.GetSender().GetLogin()}, v.AuthorLogins), pick(repo != nil && e.GetSender() != nil, []string{e.GetSender().GetAvatarURL()}, v.AuthorAvatars)
		return (pick(team != nil, v, skipDetail(d)))
	case *github.MemberEvent:
		member, v, s1 := e.GetMember(), d, e.GetSender()
		sl, su := pick(s1 != nil && s1.GetLogin() != member.GetLogin(), s1.GetLogin(), ""), pick(s1 != nil && s1.GetLogin() != member.GetLogin(), s1.GetHTMLURL(), "")
		v.Title, v.Action, v.EventCount, v.Text, v.URL, v.EventTime, v.AuthorLogins, v.AuthorAvatars = formatMemberEventTitle(e.GetAction(), e.GetChanges()), e.GetAction(), 1, formatMemberOperationLine(e.GetAction(), member.GetLogin(), member.GetHTMLURL(), sl, su, e.GetChanges()), orDefault(repoSettingsAccessURL(e.GetRepo().GetHTMLURL()), member.GetHTMLURL()), tsStr(member.GetCreatedAt()), pick(s1 != nil, []string{s1.GetLogin()}, v.AuthorLogins), pick(s1 != nil, []string{s1.GetAvatarURL()}, v.AuthorAvatars)
		return (pick(member != nil, v, skipDetail(d)))
	case *github.ReleaseEvent:
		return parseReleaseDetail(d, e)
	case *github.MembershipEvent:
		member, v := e.GetMember(), d
		v.Title, v.Action, v.Text, v.AuthorLogins, v.AuthorAvatars = "👥 Membership "+member.GetLogin()+": "+e.GetAction(), e.GetAction(), "Action: **"+e.GetAction()+"**\nMember: **"+member.GetLogin()+"**\nScope: **"+e.GetScope()+"**"+senderByText(e.GetSender(), member.GetLogin()), appendIf([]string{member.GetLogin()}, e.GetSender() != nil && e.GetSender().GetLogin() != member.GetLogin(), e.GetSender().GetLogin()), appendIf([]string{member.GetAvatarURL()}, e.GetSender() != nil && e.GetSender().GetLogin() != member.GetLogin(), e.GetSender().GetAvatarURL())
		return (pick(member != nil, v, skipDetail(d)))
	case *github.CommitCommentEvent:
		return mdD(d, e.GetComment() != nil, "💬 Commit Comment "+e.GetAction(), "**Commit comment**", e.GetComment().GetBody(), e.GetAction(), e.GetComment().GetHTMLURL(), tsStr(e.GetComment().GetCreatedAt()))
	case *github.DeploymentEvent:
		return doneD(d, e.GetDeployment() != nil, "🚀 Deployment Created", joinNonEmpty("\n", boldCode("Environment", e.GetDeployment().GetEnvironment()), boldCode("Ref", e.GetDeployment().GetRef()), e.GetDeployment().GetDescription(), boldCode("Task", e.GetDeployment().GetTask())), "", e.GetDeployment().GetURL(), tsStr(e.GetDeployment().GetCreatedAt()))
	case *github.DeploymentStatusEvent:
		return doneD(d, e.GetDeploymentStatus() != nil && e.GetDeployment() != nil, iconFor("📊", stateIconMap, e.GetDeploymentStatus().GetState())+" Deployment "+titleCase(e.GetDeploymentStatus().GetState()), joinNonEmpty("\n", boldCode("Environment", e.GetDeployment().GetEnvironment()), e.GetDeploymentStatus().GetDescription()), e.GetAction(), e.GetDeploymentStatus().GetTargetURL(), tsStr(e.GetDeploymentStatus().GetCreatedAt()))
	case *github.DiscussionEvent:
		return mdD(d, e.GetDiscussion() != nil, orDefault(discTitleMap[e.GetAction()], "💬 Discussion "+e.GetAction()), "**"+e.GetDiscussion().GetTitle()+"**", e.GetDiscussion().GetBody(), e.GetAction(), e.GetDiscussion().GetHTMLURL(), tsStr(e.GetDiscussion().GetCreatedAt()))
	case *github.DiscussionCommentEvent:
		return mdD(d, e.GetDiscussion() != nil && e.GetComment() != nil, "💬 Discussion Comment "+e.GetAction(), "**"+e.GetDiscussion().GetTitle()+"**", e.GetComment().GetBody(), e.GetAction(), e.GetComment().GetHTMLURL(), tsStr(e.GetComment().GetCreatedAt()))
	case *github.LabelEvent:
		return doneD(d, e.GetLabel() != nil, "🏷️ Label "+e.GetAction()+": "+e.GetLabel().GetName(), joinNonEmpty("\n", "**"+e.GetLabel().GetName()+"**", e.GetLabel().GetDescription(), boolStr(e.GetLabel().GetColor() != "", "`#"+e.GetLabel().GetColor()+"`", "")), e.GetAction(), "", "")
	case *github.MilestoneEvent:
		return doneD(d, e.GetMilestone() != nil, "🎯 Milestone "+e.GetAction()+": "+e.GetMilestone().GetTitle(), joinNonEmpty("\n", e.GetMilestone().GetDescription(), boolStr(!e.GetMilestone().GetDueOn().IsZero(), "**Due:** "+e.GetMilestone().GetDueOn().Format("2006-01-02"), ""), "Open: "+strconv.Itoa(e.GetMilestone().GetOpenIssues())+" / Closed: "+strconv.Itoa(e.GetMilestone().GetClosedIssues())), e.GetAction(), e.GetMilestone().GetHTMLURL(), tsStr(e.GetMilestone().GetCreatedAt()))
	case *github.PullRequestReviewThreadEvent:
		return doneD(d, e.GetPullRequest() != nil, orDefault(map[string]string{"resolved": "✅ PR Review Thread Resolved", "unresolved": "🔓 PR Review Thread Unresolved"}[e.GetAction()], "🧵 PR Review Thread "+e.GetAction()), "**"+e.GetPullRequest().GetTitle()+"**", e.GetAction(), e.GetPullRequest().GetHTMLURL(), tsStr(e.GetPullRequest().GetCreatedAt()))
	case *github.StatusEvent:
		d.SHA = sha7(e.GetSHA())
		return doneD(d, true, iconFor("📊", stateIconMap, e.GetState())+" Status: "+e.GetContext(), "**"+e.GetContext()+"** "+e.GetState()+boolStr(e.GetDescription() != "", ": "+e.GetDescription(), ""), e.GetState(), e.GetTargetURL(), tsStr(e.GetCreatedAt()))
	case *github.BranchProtectionRuleEvent:
		return doneD(d, e.GetRule() != nil, "🛡️ Branch Protection Rule "+e.GetAction(), "**"+e.GetRule().GetName()+"**", e.GetAction(), "", tsStr(e.GetRule().GetCreatedAt()))
	case *github.BranchProtectionConfigurationEvent:
		repo, v := e.GetRepo(), d
		v.Title, v.Text, v.Action, v.URL, v.EventTime = "🛡️ Branch Protection Configuration "+titleCase(e.GetAction()), strings.Join(addByLine(&v, []string{"Repository: **" + repo.GetFullName() + "**"}, e.GetSender()), "\n"), e.GetAction(), repo.GetHTMLURL(), ""
		return (pick(repo != nil, v, skipDetail(d)))
	case *github.RepositoryRulesetEvent:
		return doneD(d, e.GetRepositoryRuleset() != nil, "📋 Repository Ruleset "+e.GetAction(), "**Ruleset #"+(strconv.FormatInt(e.GetRepositoryRuleset().GetID(), 10))+"**", e.GetAction(), "", tsStr(e.GetRepositoryRuleset().GetCreatedAt()))
	case *github.SecurityAndAnalysisEvent:
		repo, v := e.GetRepository(), d
		lines := addByLine(&v, []string{"Repository: **" + repo.GetFullName() + "**"}, e.GetSender())
		prev, cur := securityAndAnalysisFromChange(e.GetChanges()), repo.GetSecurityAndAnalysis()
		lines = appSlice(appSlice(lines, prev != nil, securityAndAnalysisLines("Previous", prev)), cur != nil, securityAndAnalysisLines("Current", cur))
		v.Title, v.Action, v.Text, v.URL = "🛡️ Security & Analysis Changed", "updated", strings.Join(lines, "\n"), repo.GetHTMLURL()
		return (pick(repo != nil, v, skipDetail(d)))
	case *github.CodeScanningAlertEvent:
		return doneD(d, e.GetAlert() != nil, iconFor("🔍", csSevIconMap, e.GetAlert().GetRuleSeverity())+" Code Scanning Alert #"+strconv.Itoa(e.GetAlert().GetNumber())+" "+e.GetAction(), joinNonEmpty("\n", "**"+orDefault(e.GetAlert().GetRuleDescription(), e.GetAlert().GetRuleID())+"** (severity: "+e.GetAlert().GetRuleSeverity()+")", boldCode("Ref", e.GetRef())), e.GetAction(), e.GetAlert().GetHTMLURL(), tsStr(e.GetAlert().GetCreatedAt()))
	case *github.DependabotAlertEvent:
		return doneD(d, e.GetAlert() != nil, iconFor("🤖", sevIconMap, e.GetAlert().GetSecurityVulnerability().GetSeverity())+" Dependabot Alert #"+strconv.Itoa(e.GetAlert().GetNumber())+" "+e.GetAction(), joinNonEmpty("\n", "**"+e.GetAlert().GetDependency().GetPackage().GetName()+"** (severity: "+e.GetAlert().GetSecurityVulnerability().GetSeverity()+")", e.GetAlert().GetSecurityAdvisory().GetSummary()), e.GetAction(), e.GetAlert().GetHTMLURL(), tsStr(e.GetAlert().GetCreatedAt()))
	case *github.SecretScanningAlertEvent:
		return doneD(d, e.GetAlert() != nil, "🔐 Secret Scanning Alert #"+strconv.Itoa(e.GetAlert().GetNumber())+" "+e.GetAction(), joinNonEmpty("\n", "**Secret type:** "+orDefault(e.GetAlert().GetSecretTypeDisplayName(), e.GetAlert().GetSecretType()), boolStr(e.GetAlert().GetPubliclyLeaked(), "⚠️ **Publicly leaked**", "")), e.GetAction(), e.GetAlert().GetHTMLURL(), tsStr(e.GetAlert().GetCreatedAt()))
	case *github.RepositoryVulnerabilityAlertEvent:
		return doneD(d, e.GetAlert() != nil, iconFor("⚠️", sevIconMap, e.GetAlert().GetSeverity())+" Vulnerability Alert "+e.GetAction(), joinNonEmpty("\n", "**"+e.GetAlert().GetAffectedPackageName()+"** (severity: "+e.GetAlert().GetSeverity()+")", boolStr(e.GetAlert().GetFixedIn() != "", "**Fixed in:** "+e.GetAlert().GetFixedIn(), "")), e.GetAction(), e.GetAlert().GetExternalReference(), tsStr(e.GetAlert().GetCreatedAt()))
	case *github.SecurityAdvisoryEvent:
		return doneD(d, e.GetSecurityAdvisory() != nil, iconFor("🛡️", sevIconMap, e.GetSecurityAdvisory().GetSeverity())+" Security Advisory "+e.GetAction(), joinNonEmpty("\n", "**"+e.GetSecurityAdvisory().GetGHSAID()+"** (severity: "+e.GetSecurityAdvisory().GetSeverity()+")", e.GetSecurityAdvisory().GetSummary(), boolStr(e.GetSecurityAdvisory().GetCVEID() != "", "**CVE:** "+e.GetSecurityAdvisory().GetCVEID(), "")), e.GetAction(), e.GetSecurityAdvisory().GetHTMLURL(), tsStr(e.GetSecurityAdvisory().GetPublishedAt()))
	case *github.TeamAddEvent:
		team, repo, v := e.GetTeam(), e.GetRepo(), d
		sl, su := teamEventSender(e.GetSender())
		v.Action, v.Title, v.URL, v.Text = "added", pick(repo != nil, "👥 Team access added", "👥 Team Added: "+team.GetName()), pick(repo != nil, repoSettingsAccessURL(repo.GetHTMLURL()), team.GetHTMLURL()), pick(repo != nil, formatTeamAccessOperationLine("added", team.GetName(), team.GetHTMLURL(), sl, su, formatTeamAccessAddedDetails(team)), "**Team:** ["+team.GetName()+"]("+team.GetHTMLURL()+")")
		setSenderAuthor(&v, e.GetSender())
		return (pick(team != nil, v, skipDetail(d)))
	case *github.PageBuildEvent:
		return doneD(d, e.GetBuild() != nil, iconFor("📄", map[string]string{"built": "✅", "building": "⏳", "errored": "❌"}, e.GetBuild().GetStatus())+" Page Build "+titleCase(e.GetBuild().GetStatus()), "Pages build "+e.GetBuild().GetStatus()+" in "+FormatDuration(time.Duration(e.GetBuild().GetDuration())*time.Second), e.GetBuild().GetStatus(), "", tsStr(e.GetBuild().GetCreatedAt()))
	case map[string]any:
		return pick(h == "repository_advisory", parseRepoAdvisoryMap(d, e), d)
	}
	return d
}
func formatPersonalAccessTokenPermissions(a *github.PersonalAccessTokenPermissions) []string {
	return append(append(formatPermissionGroup("organization", a.GetOrg()), formatPermissionGroup("repository", a.GetRepo())...), formatPermissionGroup("other", a.GetOther())...)
}
func formatPermissionGroup(scope string, permissions map[string]string) []string {
	keys := make([]string, 0, len(permissions))
	for key := range permissions {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var lines []string
	for _, key := range keys {
		lines = append(lines, "- `"+scope+"."+key+"`: **"+permissions[key]+"**")
	}
	return lines
}
func formatMemberOperationLine(a, b, c, d, e string, g *github.MemberChanges) string {
	line := "- **" + orDefault(a, "updated") + "** member " + boldMarkdownLink(b, c)
	line += boolStr(d != "" && d != b, " by "+boldMarkdownLink(d, e), "")
	return line + joinDetails(formatMemberChangeDetails(g))
}
func joinDetails(s []string) string { return boolStr(len(s) > 0, "; "+strings.Join(s, "; "), "") }
func boldMarkdownLink(s, b string) string {
	return boolStr(s == "", "", boolStr(b == "", "**"+s+"**", "**["+s+"]("+b+")**"))
}
func repoSettingsAccessURL(s string) string {
	return boolStr(s == "", "", strings.TrimRight(s, "/")+"/settings/access")
}
func teamEventSender(a *github.User) (string, string) { return a.GetLogin(), a.GetHTMLURL() }
func formatTeamAccessEventTitle(b string, c *github.TeamChange) string {
	a := orDefault(b, "updated")
	return "👥 Team access " + boolStr(a == "edited" && c != nil && c.GetRepository() != nil, "edited", a)
}
func formatTeamAccessOperationLine(a, b, c, d, e string, g []string) string {
	line := "- **" + orDefault(a, "updated") + "** team " + boldMarkdownLink(b, c)
	line += boolStr(d != "", " by "+boldMarkdownLink(d, e), "")
	return line + joinDetails(g)
}
func formatTeamAccessAddedDetails(team *github.Team) []string {
	permission := team.GetPermission()
	return pick(permission != "", []string{formatMemberChangeValue("permission", "", permission)}, nil)
}
func formatTeamAccessChangeDetails(team *github.Team, changes *github.TeamChange) []string {
	from := changes.GetRepository().GetPermissions().GetFrom()
	detail, ok := formatMemberChangeValue("permission", teamPermissionFromFlags(from), team.GetPermission()), changes != nil && changes.GetRepository() != nil && changes.GetRepository().GetPermissions() != nil && from != nil
	return pick(ok, pick(detail != "", []string{detail}, nil), formatTeamAccessAddedDetails(team))
}
func teamPermissionFromFlags(s *github.TeamPermissionsFrom) string {
	return boolStr(s.GetAdmin(), "admin", boolStr(s.GetPush(), "write", boolStr(s.GetPull(), "read", "")))
}
func formatMemberEventTitle(action string, changes *github.MemberChanges) string {
	a := orDefault(action, "updated")
	sub := pick(changes.GetPermission() != nil && changes.GetRoleName() != nil, "access edited", pick(changes.GetPermission() != nil, "permission edited", pick(changes.GetRoleName() != nil, "role edited", a)))
	return "👤 Member " + boolStr(a == "edited" && changes != nil, sub, a)
}
func formatMemberChangeDetails(changes *github.MemberChanges) []string {
	pv, rv := formatMemberChangeValue("permission", changes.GetPermission().GetFrom(), changes.GetPermission().GetTo()), formatMemberChangeValue("role_name", changes.GetRoleName().GetFrom(), changes.GetRoleName().GetTo())
	return appendIf(appendIf(nil, pv != "", pv), rv != "", rv)
}
func formatMemberChangeValue(s, b, a string) string {
	return boolStr(b != "" && a != "", s+": `"+b+"` -> `"+a+"`", boolStr(b != "", s+" from `"+b+"`", boolStr(a != "", s+" to `"+a+"`", "")))
}
func securityAndAnalysisFromChange(s *github.SecurityAndAnalysisChange) *github.SecurityAndAnalysis {
	return pick(s == nil || s.GetFrom() == nil, nil, s.GetFrom().GetSecurityAndAnalysis())
}
func securityAndAnalysisLines(a string, b *github.SecurityAndAnalysis) []string {
	pairs := [][2]string{{"Advanced security", b.GetAdvancedSecurity().GetStatus()}, {"Secret scanning", b.GetSecretScanning().GetStatus()}, {"Secret scanning push protection", b.GetSecretScanningPushProtection().GetStatus()}, {"Secret scanning validity checks", b.GetSecretScanningValidityChecks().GetStatus()}, {"Dependabot security updates", b.GetDependabotSecurityUpdates().GetStatus()}}
	var lines []string
	for _, p := range pairs {
		lines = appendIf(lines, p[1] != "", a+" "+p[0]+": **"+p[1]+"**")
	}
	return lines
}
func splitNonEmpty(text, sep string) []string {
	out := []string{}
	for _, part := range strings.Split(text, sep) {
		out = appendIf(out, strings.TrimSpace(part) != "", strings.TrimSpace(part))
	}
	return pick(len(out) == 0, nil, out)
}
func splitPushTextGroups(s string) []string {
	return splitNonEmpty(strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "<br>---<br>", pushGroupSeparator), pushGroupSeparator)
}

const pushVisibleCommits, pushMinFoldedCommits = 5, 5

func renderPushGroups(a *Card, b [][]string) {
	rendered := 0
	for _, commits := range b {
		if len(commits) == 0 {
			continue
		}
		condDo(rendered > 0, func() { a.AddDivider() })
		a.AddMarkdown(strings.Join(commits, "<br>"))
		rendered++
	}
}
func addPushMarkdown(a *Card, b EventDetail) {
	groups := splitPushTextGroups(b.Text)
	var byGroup [][]string
	total := 0
	for _, g := range groups {
		c := (splitNonEmpty(g, "<br>"))
		byGroup, total = appendIf(byGroup, len(c) > 0, c), total+len(c)
	}
	if total == 0 {
		a.AddMarkdown(b.Text)
		return
	}
	if total >= pushVisibleCommits+pushMinFoldedCommits {
		vis := make([][]string, len(byGroup))
		var folded []string
		rem := pushVisibleCommits
		for i, c := range byGroup {
			n := min(rem, len(c))
			vis[i], rem, folded = c[:n], rem-n, appendIf(folded, n < len(c), strings.Join(c[n:], "<br>"))
		}
		renderPushGroups(a, vis)
		a.AddCollapsiblePanel("📝 展开查看其余 "+strconv.Itoa(total-pushVisibleCommits)+" 条提交", strings.Join(folded, "<br>---<br>"))
		return
	}
	renderPushGroups(a, byGroup)
}
func titleCase(s string) string {
	runes := []rune(s)
	if len(runes) == 0 {
		return ""
	}
	runes[0] = pick(runes[0] >= 'a' && runes[0] <= 'z', runes[0]-32, runes[0])
	return string(runes)
}

var templateColorRules = [][2]any{{"red", []string{"❌", "💥", "💔", "failed", "Failure", "Failed"}}, {"green", []string{"✅", "succeeded", "Success", "Succeeded"}}, {"orange", []string{"⏳", "🏃", "running", "Started", "Running"}}, {"grey", []string{"🗑️", "Deleted"}}, {"purple", []string{"🏷️", "Tag", "New Tag"}}, {"turquoise", []string{"🚀", "Release", "Pre-release"}}, {"wathet", []string{"🆕", "New Branch", "New Commits", "commits"}}, {"indigo", []string{"🥕", "PullRequest", "PR"}}}

func GetTemplate(a string) string {
	for _, r := range templateColorRules {
		if ContainsAny(a, r[1].([]string)...) {
			return r[0].(string)
		}
	}
	return "blue"
}
func extractPRNumber(a string) string {
	if m111 := prMergeRegex.FindStringSubmatch(a); len(m111) > 1 {
		return m111[1]
	}
	return ""
}
func parseRunIDFromURL(a string) int64 {
	idx := strings.LastIndex(a, "/runs/")
	if idx < 0 {
		return 0
	}
	rem, n, id := a[idx+6:], 0, int64(0)
	n = digitRunLen(rem)
	if n > 0 {
		fmt.Sscanf(rem[:n], "%d", &id)
	}
	return id
}
func afterFirst(s, a string) string { _, b, ok := strings.Cut(s, a); return pick(ok, b, "") }
func getCIStatusesForParent(a context.Context, b string) []CIStatus {
	if DB == nil || b == "" {
		return nil
	}
	var records []MessageRecord
	if err := DB.NewSelect().Model(&records).Where("parent_msg_id = ?", b).Where("event_type IN ('workflow_run', 'workflow_job', 'check_run', 'check_suite')").Order("id DESC").Scan(a); err != nil {
		return nil
	}
	statuses, seen := []CIStatus(nil), make(map[string]bool)
	for _, r := range records {
		var detail EventDetail
		_ = json.Unmarshal([]byte(r.Content), &detail)
		title, upd := detail.Title, r.UpdatedAt.Format(time.RFC3339)
		wf, concl := boolStr(strings.Contains(title, ": "), afterFirst(title, ": "), title), pick(strings.Contains(title, "✅"), "success", pick(strings.Contains(title, "❌"), "failure", ""))
		st := pick(concl == "" && (strings.Contains(title, "⏳") || strings.Contains(title, "⚙️")), "in_progress", "completed")
		fb := []CIStatus{{WorkflowName: wf, Status: st, Conclusion: concl, RunID: parseRunIDFromURL(detail.URL), Duration: strings.TrimSpace(afterFirst(detail.Text, " in ")), UpdatedAt: upd}}
		for _, cs := range pick(len(detail.CIStatuses) > 0, detail.CIStatuses, fb) {
			cs.UpdatedAt = orDefault(cs.UpdatedAt, upd)
			statuses = uniqAdd(seen, statuses, orDefault(cs.JobName, cs.WorkflowName), true, cs)
		}
	}
	return statuses
}
func renderCIStatuses(statuses []CIStatus, repoURL string) string {
	if len(statuses) == 0 {
		return ""
	}
	var groups []CIStatus
	jobsByRun := make(map[string][]CIStatus)
	for _, cs := range statuses {
		isJob, k := strings.HasPrefix(cs.WorkflowName, "job:"), strconv.FormatInt(cs.ParentRunID, 10)
		condDo(isJob && cs.ParentRunID > 0, func() { jobsByRun[k] = upsertRenderedCIStatus(jobsByRun[k], cs) })
		groups = appendIf(groups, !isJob, cs)
	}
	attached := make(map[string]bool)
	var lines []string
	for _, wf := range groups {
		k := strconv.FormatInt(wf.RunID, 10)
		attached[k], lines = true, append(lines, renderSingleCIStatus(wf, repoURL, false))
		for _, job := range jobsByRun[k] {
			lines = append(lines, renderSingleCIStatus(job, repoURL, true))
		}
	}
	var unattached []string
	for k := range jobsByRun {
		unattached = appendIf(unattached, !attached[k], k)
	}
	sort.Strings(unattached)
	for _, k := range unattached {
		for _, job := range jobsByRun[k] {
			lines = append(lines, renderSingleCIStatus(job, repoURL, false))
		}
	}
	return strings.Join(lines, "<br>")
}
func upsertRenderedCIStatus(a []CIStatus, b CIStatus) []CIStatus {
	for i, existing := range a {
		if existing.WorkflowName == b.WorkflowName {
			a[i] = b
			return a
		}
	}
	return append(a, b)
}
func cleanCIStatusDisplayName(a string) string {
	for {
		trimmed := strings.TrimSpace(a)
		next := trimWorkflowTitlePrefix(trimCIStatusIcon(trimmed))
		if next == trimmed {
			return trimmed
		}
		a = next
	}
}
func trimCIStatusIcon(a string) string {
	for _, icon := range []string{"✅", "❌", "⏳", "⚙️", "🚫", "🕒", "⏭️", "➖", "⚠️"} {
		if strings.HasPrefix(a, icon) {
			return strings.TrimSpace(a[len(icon):])
		}
	}
	return a
}

var workflowTitlePrefixes = []string{"workflow succeeded: ", "workflow failed: ", "workflow running: ", "workflow started: ", "workflow requested: ", "workflow queued: ", "workflow waiting: ", "workflow completed: ", "workflow cancelled: ", "workflow canceled: ", "workflow timed_out: ", "workflow timed out: ", "workflow neutral: ", "workflow skipped: ", "workflow action_required: ", "workflow action required: ", "workflow startup failure: ", "workflow startup_failure: ", "workflow stale: "}

func trimWorkflowTitlePrefix(a string) string {
	lower := strings.ToLower(a)
	for _, p := range workflowTitlePrefixes {
		if strings.HasPrefix(lower, p) {
			return strings.TrimSpace(a[len(p):])
		}
	}
	m := workflowTitlePrefixRe.FindString(a)
	return pick(m != "", strings.TrimSpace(a[len(m):]), a)
}

var concCIMap = map[string][2]string{"success": {"✅", "succeeded"}, "failure": {"❌", "failed"}, "cancelled": {"🚫", "cancelled"}, "timed_out": {"❌", "timed out"}, "skipped": {"⏭️", "skipped"}, "neutral": {"➖", "neutral"}, "action_required": {"⚠️", "action required"}}
var statusCIMap = map[string][2]string{"requested": {"⚙️", "requested"}, "queued": {"🕒", "queued"}, "waiting": {"🕒", "waiting"}, "pending": {"🕒", "pending"}, "in_progress": {"⏳", "running"}, "completed": {"✅", "completed"}}

func ciStateDisplay(status, conclusion string) (string, string) {
	c, ok := concCIMap[conclusion]
	s, ok2 := statusCIMap[status]
	v := pick(ok, c, pick(conclusion != "", [2]string{"⚠️", strings.ReplaceAll(conclusion, "_", " ")}, pick(ok2, s, [2]string{"⚙️", orDefault(status, "started")})))
	return v[0], v[1]
}
func renderSingleCIStatus(a CIStatus, b string, c bool) string {
	icon, statusText := ciStateDisplay(a.Status, a.Conclusion)
	statusText = pick(a.Conclusion == "success", "passed", statusText)
	durationPart, runLink := boolStr(a.Duration != "", " ("+a.Duration+")", ""), boolStr(b != "" && a.RunID > 0 && !c, " ([logs]("+b+"/actions/runs/"+strconv.FormatInt(a.RunID, 10)+"))", "")
	displayName := boolStr(strings.HasPrefix(a.WorkflowName, "job:"), a.JobName, a.WorkflowName)
	return boolStr(c, "↳ ", "") + icon + " " + cleanCIStatusDisplayName(displayName) + " **" + statusText + "**" + durationPart + runLink
}
func ciFailed(a []CIStatus) bool {
	for _, cs := range a {
		if ciConclusionNeedsAttention(cs.Conclusion) {
			return true
		}
	}
	return false
}
func ciConclusionNeedsAttention(c string) bool {
	return c == "failure" || c == "cancelled" || c == "timed_out" || c == "startup_failure" || c == "action_required"
}
func makeCIActionButtons(a []CIStatus, b string) []ActionButton {
	if b == "" {
		return nil
	}
	btns, seen := []ActionButton(nil), make(map[int64]bool)
	for _, cs := range a {
		btns = uniqAdd(seen, btns, cs.RunID, ciConclusionNeedsAttention(cs.Conclusion) && cs.RunID > 0, ActionButton{Text: "View " + cleanCIStatusDisplayName(pick(strings.HasPrefix(cs.WorkflowName, "job:") && cs.JobName != "", cs.JobName, cs.WorkflowName)) + " Logs", URL: b + "/actions/runs/" + strconv.FormatInt(cs.RunID, 10), Type: "danger"})
	}
	return pick(len(btns) > 0, append(btns[:min(1, len(btns))], ActionButton{Text: "View All Workflows", URL: b + "/actions", Type: "default"}), btns)
}
func buildSenderText(a, b string, c []string) string {
	if len(c) == 0 {
		return "[" + a + "](" + b + ")"
	}
	links := make([]string, 0, len(c))
	for _, l := range c {
		links = append(links, "["+l+"](https://github.com/"+l+")")
	}
	return pick(len(c) == 1, links[0], strings.Join(links, "  "))
}
func buildSummaryRow(a, b string, c []string) map[string]any {
	if len(c) == 0 {
		return nil
	}
	avatarCols := make([]any, 0, len(c)+1)
	for _, key := range c {
		avatarCols = append(avatarCols, map[string]any{"tag": "column", "width": "auto", "elements": []any{map[string]any{"tag": "img", "img_key": key, "custom_width": 20, "mode": "crop_center", "alt": map[string]string{"tag": "plain_text", "content": "avatar"}}}})
	}
	avatarCols = append(avatarCols, map[string]any{"tag": "column", "width": "auto", "elements": []any{map[string]any{"tag": "markdown", "content": b}}})
	return map[string]any{"tag": "column_set", "flex_mode": "flow", "horizontal_spacing": "small", "columns": []any{map[string]any{"tag": "column", "width": "weighted", "weight": 3, "vertical_align": "center", "elements": []any{map[string]any{"tag": "markdown", "content": a}}}, map[string]any{"tag": "column", "width": "weighted", "weight": 2, "vertical_align": "center", "elements": []any{map[string]any{"tag": "column_set", "flex_mode": "flow", "horizontal_spacing": "small", "columns": avatarCols}}}}}
}
func addMDIf(a *Card, b bool, s string) { condDo(b, func() { a.AddMarkdown(s) }) }
func addSummaryRow(a *Card, b, c, d string, e []string) {
	if r := buildSummaryRow(b, c, e); r != nil {
		a.Body.Elements = append(a.Body.Elements, r)
	} else {
		a.AddMarkdown(d)
	}
}
func buildDeletedRefs(d EventDetail, a string) string {
	tagIcon, linkPrefix := boolStr(d.IsTag, "🏷️", "🌿"), boolStr(d.IsTag, "/releases/tag/", "/tree/")
	var out []string
	for _, name := range extractRefs(d.Text) {
		out = append(out, tagIcon+" "+pick(a != "", "["+name+"]("+a+linkPrefix+name+")", name))
	}
	return pick(d.RefName != "", tagIcon+" "+pick(d.RefURL != "", "["+d.RefName+"]("+d.RefURL+")", d.RefName), strings.Join(out, "<br>"))
}
func addCardTime(a *Card, b EventDetail) {
	t, err := time.Parse(time.RFC3339, b.EventTime)
	if err != nil {
		return
	}
	s := fmt.Sprintf(`<local_datetime millisecond="%d" format_type="date"></local_datetime> <local_datetime millisecond="%d" format_type="time_sec"></local_datetime>`, t.UnixMilli(), t.UnixMilli())
	t2, err2 := time.Parse(time.RFC3339, b.EventTimeEnd)
	s += pick(err2 == nil, fmt.Sprintf(` ~ <local_datetime millisecond="%d" format_type="time_sec"></local_datetime>`, t2.UnixMilli()), "")
	a.AddMarkdown("🕐 " + s)
}
func buildCardButtons(a *Card, b EventDetail, c string) {
	btns := pick(ciFailed(b.CIStatuses), makeCIActionButtons(b.CIStatuses, c), appendIf(nil, b.URL != "" && !ContainsAny(b.Title, "commits", "Deleted", "Created"), ActionButton{Text: "View Details", URL: b.URL, Type: boolStr(ContainsAny(b.Title, "❌", "💥"), "danger", "primary")}))
	a.AddActions("flow", btns...)
}
func BuildCard(a context.Context, b, c, d, e string, g EventDetail) *Card {
	card := NewCard()
	card.Header.Title, card.Header.Template = CardText{Tag: "plain_text", Content: g.Title}, GetTemplate(g.Title)
	repoUrl := boolStr(g.RepoURL == "" && b != "", "https://github.com/"+b, g.RepoURL)
	card.Header.Title = pick(g.IsDeleted && b != "", CardText{Tag: "plain_text", Content: strings.SplitN(g.Title, ":", 2)[0] + ": " + b}, card.Header.Title)
	senderText, avatars := buildSenderText(c, d, g.AuthorLogins), pick(len(g.AuthorAvatars) == 0 && e != "", []string{e}, g.AuthorAvatars)
	var resolved []string
	for _, u := range avatars[:min(3, len(avatars))] {
		k1 := GetImageKey(a, u)
		resolved = appendIf(resolved, k1 != "", k1)
	}
	if g.IsDeleted {
		repoLine := boolStr(repoUrl != "", "["+b+"]("+repoUrl+")", b)
		addSummaryRow(card, repoLine, senderText, repoLine+" / 👤 "+senderText, resolved)
		refs := buildDeletedRefs(g, repoUrl)
		addMDIf(card, refs != "", refs)
		u := orDefault(g.URL, repoUrl)
		condDo(u != "", func() { card.AddActions("flow", ActionButton{Text: "View Details", URL: u, Type: "default"}) })
	} else {
		meta := boolStr(b != "", "📦 ["+b+"]("+repoUrl+")", "")
		link, shaP := orDefault(g.RefURL, repoUrl), boolStr(g.SHA != "" && repoUrl != "", " ([`"+g.SHA+"`]("+repoUrl+"/commit/"+orDefault(g.FullSHA, g.SHA)+"))", "")
		refP := boolStr(g.RefName != "", boolStr(g.IsTag, "🏷️", "🌿")+" ["+g.RefName+"]("+link+")"+shaP, "")
		meta = pick(refP != "", boolStr(meta != "", meta+" / ", "")+refP, meta)
		addSummaryRow(card, meta, senderText, boolStr(meta != "", meta+" / ", "")+"👤 "+senderText, resolved)
		if g.Action == "push" && g.Text != "" && len(g.CIStatuses) == 0 {
			addPushMarkdown(card, g)
		}
		addMDIf(card, g.Text != "" && len(g.CIStatuses) == 0 && g.Action != "push", g.Text)
		s := renderCIStatuses(g.CIStatuses, repoUrl)
		addMDIf(card, s != "", s)
		addMDIf(card, g.Notice != "", g.Notice)
		addMDIf(card, g.FoldableBody != "", g.FoldableBody)
		buildCardButtons(card, g, repoUrl)
	}
	addCardTime(card, g)
	return card
}
func ContainsAny(s string, a ...string) bool {
	for _, sub := range a {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}
func extractRefs(a string) []string {
	var names []string
	seen := make(map[string]bool)
	for _, line := range strings.Split(a, "\n") {
		name := extractRefName(line)
		names = uniqAdd(seen, names, name, name != "", name)
	}
	return names
}
func extractRefName(a string) string {
	a = strings.TrimLeftFunc(a, func(r rune) bool { return r > 0x7F || unicode.IsSpace(r) })
	_, rest, ok := strings.Cut(a, "[")
	name, _, ok2 := strings.Cut(rest, "]")
	return pick(ok && ok2 && strings.TrimSpace(name) != "", strings.TrimSpace(name), strings.TrimSpace(a))
}
func escapeCodeHTML(s string) string {
	if strings.IndexByte(s, '`') < 0 {
		return s
	}
	var buf strings.Builder
	for i := 0; i < len(s); {
		isF := strings.HasPrefix(s[i:], "```")
		fe, be := strings.Index(subStr(s, i+3, len(s)), "```"), strings.IndexByte(subStr(s, i+1, len(s)), '`')
		if isF && fe >= 0 {
			buf.WriteString("```" + (strings.ReplaceAll(strings.ReplaceAll(s[i+3:i+3+fe], "<", "＜"), ">", "＞")) + "```")
			i += fe + 6
		} else if s[i] == '`' && be >= 0 {
			buf.WriteString("`" + (strings.ReplaceAll(strings.ReplaceAll(s[i+1:i+1+be], "<", "＜"), ">", "＞")) + "`")
			i += be + 2
		} else {
			buf.WriteByte(s[i])
			i++
		}
	}
	return buf.String()
}

var prMergeRegex = regexp.MustCompile(`(?i)Merge pull request #(\d+)`)
var conventionalRegex = regexp.MustCompile(`(?i)(feat|fix|docs|style|refactor|perf|test|build|ci|chore|revert|ref)(\([^)]+\))?(!?):`)
var markdownListRe = regexp.MustCompile(`(?:^|\n)[ \t]*(?:[-*+]|\d+\.)[ \t]+`)

func containsMarkdownList(s string) bool { return markdownListRe.MatchString(s) }

var workflowTitlePrefixRe = regexp.MustCompile(`(?i)^Workflow (Succeeded|Failed|Running|Started|Requested|Queued|Waiting|Completed|Cancelled|Canceled|Timed[_ ]?Out|Neutral|Skipped|Action[_ ]?Required|Startup[_ ]?Failure|Stale):\s*`)

func isWordByte(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '_'
}
func hexRun(s string) bool {
	n := len(s)
	return n >= 7 && n <= 40 && (strings.TrimLeft(s, "0123456789abcdef") == "") && (n >= 10 || !(strings.TrimLeft(s, "0123456789") == ""))
}
func digitRunLen(s string) int { return len(s) - len(strings.TrimLeft(s, "0123456789")) }
func issueEnd(s string, i int) int {
	j := i + 1 + digitRunLen(s[i+1:])
	ok, run := (i == 0 || strings.IndexByte(" \t\n\f\r,.-=(", s[i-1]) >= 0) && j > i+1 && (j == len(s) || !isWordByte(s[j])), j-i-1
	return pick(ok && (run < 10 || run > 40), j, -1)
}
func byteAt(s string, i int) byte {
	if uint(i) >= uint(len(s)) {
		return 0
	}
	return s[i]
}
func subStr(s string, a, b int) string {
	a = min(max(a, 0), len(s))
	return s[a:min(max(b, a), len(s))]
}
func Linkify(text, repoURL string) string {
	if repoURL == "" || text == "" {
		return text
	}
	var b strings.Builder
	b.Grow((len(text) + 16))
	last, i := 0, 0
	for i < len(text) {
		if text[i] == '#' {
			if e := issueEnd(text, i); e >= 0 {
				b.WriteString(text[last:i])
				b.WriteString("[#" + text[i+1:e] + "](" + repoURL + "/issues/" + text[i+1:e] + ")")
				last, i = e, e
				continue
			}
		}
		if !isWordByte(text[i]) {
			i++
			continue
		}
		j := i
		for ; j < len(text) && isWordByte(text[j]); j++ {
		}
		if hexRun(text[i:j]) {
			b.WriteString(text[last:i])
			b.WriteString("[" + text[i:i+7] + "](" + repoURL + "/commit/" + text[i:j] + ")")
			last = j
		}
		i = j
	}
	if last == 0 {
		return text
	}
	return b.String() + text[last:]
}
func SafeText(s string, maxRunes int) string {
	if s == "" {
		return ""
	}
	plain := !strings.ContainsAny(s, "<>")
	if !plain {
		s = (strings.ReplaceAll(strings.ReplaceAll(s, "<", "＜"), ">", "＞"))
	}
	if maxRunes < 0 {
		return string([]rune(s)[:maxRunes]) + "..."
	}
	if len(s) <= maxRunes {
		return s
	}
	pos := 0
	for r := 0; r < maxRunes && (plain || pos < len(s)); r++ {
		_, sz := utf8.DecodeRuneInString(s[pos:])
		pos += sz
	}
	if pos >= len(s) {
		return s
	}
	if plain && utf8.ValidString(s[:pos]) {
		return s[:pos] + "..."
	}
	return string([]rune(s[:pos])) + "..."
}

var emojiCodes = emoji.CodeMap()

func flagStr(c string) string {
	if len(c) == 9 && strings.HasPrefix(c, ":flag-") && isAZ(byteAt(c, 6)) && isAZ(byteAt(c, 7)) {
		return string(rune('\U0001F1E6')+rune(byteAt(c, 6))-'a') + string(rune('\U0001F1E6')+rune(byteAt(c, 7))-'a')
	}
	return ""
}
func emojizeToken(c string) string {
	if v, ok := emojiCodes[c]; ok {
		return v + emoji.ReplacePadding
	}
	return orDefault(flagStr(c), c)
}
func isAZ(b byte) bool { return b >= 'a' && b <= 'z' }
func emojize(s string) string {
	if !utf8.ValidString(s) {
		return emoji.Sprint(s)
	}
	if strings.IndexByte(s, ':') < 0 {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	pos := 0
	for pos < len(s) {
		rel := strings.IndexByte(s[pos:], ':')
		if rel < 0 {
			b.WriteString(s[pos:])
			break
		}
		p := pos + rel
		b.WriteString(s[pos:p])
		q := p
		for q < len(s) && s[q] == ':' {
			q++
		}
		b.WriteString(strings.Repeat(":", max(q-1-p, 0)))
		start, i := q-1, q
		for i < len(s) {
			r, size := utf8.DecodeRuneInString(s[i:])
			i += size
			if r == ':' || unicode.IsSpace(r) {
				break
			}
		}
		b.WriteString(emojizeToken(s[start:i]))
		pos = i
	}
	return b.String()
}

var convKeywords = [12]string{"feat", "fix", "docs", "style", "refactor", "perf", "test", "build", "ci", "chore", "revert", "ref"}

func convColonEnd(s string, j int) int {
	return pick(byteAt(s, j) == '!' && byteAt(s, j+1) == ':', j+2, pick(byteAt(s, j) == ':', j+1, -1))
}
func convKwAt(s string, p int, kw string) int {
	j := p + len(kw)
	rel := strings.IndexByte(subStr(s, j+1, len(s)), ')')
	pe := convColonEnd(s, j+rel+2)
	res := pick(byteAt(s, j) == '(' && rel >= 1 && pe > 0, pe, convColonEnd(s, j))
	return pick(matchFold(s, p, kw), res, -1)
}
func convMatchAt(s string, p int) int {
	for _, kw := range convKeywords {
		if e := convKwAt(s, p, kw); e > 0 {
			return e
		}
	}
	return -1
}
func convRegexReplace(msg string) string {
	matches := conventionalRegex.FindAllStringIndex(msg, -1)
	var result strings.Builder
	last := 0
	for _, match := range matches {
		result.WriteString(msg[last:match[1]] + pick(needConvSpace(msg, match[1]), " ", ""))
		last = match[1]
	}
	return result.String() + msg[last:]
}
func needConvSpace(s string, end int) bool {
	return end < len(s) && s[end] != ' ' && s[end] != '\n' && s[end] != '\t'
}

func normalizeConventional(msg string) string {
	if strings.IndexByte(msg, ':') < 0 {
		return msg
	}
	if strings.ContainsRune(msg, '\u017f') || strings.ContainsRune(msg, '\u212a') {
		return convRegexReplace(msg)
	}
	var b strings.Builder
	b.Grow(len(msg))
	last, pos := 0, 0
	for pos < len(msg) {
		matched := false
		for p := pos; p < len(msg) && !matched; p++ {
			switch msg[p] | 0x20 {
			case 'f', 'd', 's', 'r', 'p', 't', 'b', 'c':
			default:
				continue
			}
			if end := convMatchAt(msg, p); end > 0 {
				b.WriteString(msg[last:end])
				if needConvSpace(msg, end) {
					b.WriteByte(' ')
				}
				last, pos, matched = end, end, true
			}
		}
		if !matched {
			break
		}
	}
	if last == 0 {
		return msg
	}
	return b.String() + msg[last:]
}
func ProcessCommitMessage(a string, b string) string {
	a = strings.TrimSpace(a)
	a = emojize(a)
	if b != "" {
		a = Linkify(a, b)
	}
	return normalizeConventional(a)
}
func durPart(v int64, u string) string {
	return strconv.FormatInt(v, 10) + " " + u + boolStr(v > 1, "s", "")
}
func FormatDuration(d time.Duration) string {
	d = d.Round(time.Second)
	h, m, s := int64(d/time.Hour), int64(d/time.Minute%60), int64(d/time.Second%60)
	q := appendIf(appendIf(nil, h > 0, durPart(h, "hour")), m > 0, durPart(m, "minute"))
	return strings.Join(appendIf(q, len(q) == 0 || s > 0, durPart(s, "second")), " ")
}

type tagReplacer struct {
	src  string
	b    strings.Builder
	last int
}

func (r *tagReplacer) cut(start, end int) {
	r.b.Grow(len(r.src))
	r.b.WriteString(r.src[r.last:start])
	r.last = end
}
func (r *tagReplacer) done() string { return r.b.String() + r.src[r.last:] }
func isHTMLSpace(b byte) bool       { return b == ' ' || b == '\t' || b == '\n' || b == '\f' || b == '\r' }
func skipHTMLSpace(s string, i int) int {
	for i < len(s) && isHTMLSpace(s[i]) {
		i++
	}
	return i
}
func indexByteFrom(s string, b byte, f int) int {
	f = min(max(f, 0), len(s))
	r := strings.IndexByte(s[f:], b)
	return pick(r >= 0, f+r, -1)
}
func blockEnd(s, openLit, closeLit string, from int) (int, int, int, int) {
	st := indexFoldFrom(s, openLit, from)
	gt := indexByteFrom(s, '>', st+len(openLit))
	cl := indexFoldFrom(s, closeLit, max(gt+1, 0))
	en := pick(st >= 0 && gt >= 0 && cl >= 0, cl+len(closeLit), -1)
	return st, gt + 1, cl, en
}
func findSpecialClose(s, pre string, from, mode int) int {
	for p := indexFoldFrom(s, pre, from); p >= 0; p = indexFoldFrom(s, pre, p+1) {
		c := byteAt(s, p+len(pre))
		if byteAt(s, p+len(pre)+1) == '>' && (mode == 1 && (c|0x20 == 'd' || c|0x20 == 'h') || mode == 2 && c >= '1' && c <= '6') {
			return p
		}
	}
	return -1
}
func openEndFold(s string, i int, opens []string) int {
	for _, o := range opens {
		if matchFold(s, i, o) {
			if j := skipHTMLSpace(s, i+len(o)); byteAt(s, j) == '>' {
				return j + 1
			}
		}
	}
	return -1
}
func closeMatch(s string, from int, closes []string) (int, int) {
	ci, clen := -1, 0
	for _, c := range closes {
		p := indexFoldFrom(s, c, from)
		ci, clen = pick(p >= 0 && (ci < 0 || p < ci), p, ci), pick(p >= 0 && (ci < 0 || p < ci), len(c), clen)
	}
	return ci, clen
}

type hRule struct {
	kind          int
	opens, closes []string
	pre, post     string
}

func applyHRule(s string, r hRule) string {
	if strings.IndexByte(s, '<') < 0 {
		return s
	}
	rep := tagReplacer{src: s}
	for pos := 0; pos < len(s); {
		i := indexByteFrom(s, '<', pos)
		next, end, txt := matchHRule(s, i, r)
		if i < 0 || next < 0 {
			break
		}
		if end >= 0 {
			rep.cut(i, end)
			rep.b.WriteString(txt)
		}
		pos = next
	}
	return rep.done()
}
func matchHRule(s string, i int, r hRule) (int, int, string) {
	switch r.kind {
	case 0:
		j := skipHTMLSpace(s, i+len(r.opens[0]))
		j += pick(byteAt(s, j) == '/', 1, 0)
		e := pick(matchFold(s, i, r.opens[0]) && byteAt(s, j) == '>', j+1, -1)
		return pick(e >= 0, e, i+1), e, pick(e >= 0, r.pre, "")
	case 1:
		cs := openEndFold(s, i, r.opens)
		ci, cl := -1, 0
		if cs >= 0 {
			ci, cl = closeMatch(s, cs, r.closes)
		}
		if ci < 0 {
			return pick(cs < 0, i+1, -1), -1, ""
		}
		return ci + cl, ci + cl, r.pre + s[cs:ci] + r.pre
	case 2:
		ol, clLit := "<"+r.opens[0], "</"+r.opens[0]+">"
		if !matchFold(s, i, ol) || isWordByte(byteAt(s, i+len(ol))) {
			return i + 1, -1, ""
		}
		gt := indexByteFrom(s, '>', i+len(ol))
		cl := indexFoldFrom(s, clLit, pick(gt >= 0, gt+1, len(s)))
		if gt >= 0 && cl >= 0 {
			return cl + len(clLit), cl + len(clLit), r.pre + s[gt+1:cl] + r.post
		}
		return -1, -1, ""
	case 3:
		if !matchFold(s, i, "<h") || i+3 >= len(s) || s[i+2] < '1' || s[i+2] > '6' || isWordByte(s[i+3]) {
			return i + 1, -1, ""
		}
		gt := indexByteFrom(s, '>', i+3)
		c := findSpecialClose(s, "</h", pick(gt >= 0, gt+1, len(s)), 2)
		if gt >= 0 && c >= 0 {
			return c + 5, c + 5, "\n" + strings.TrimSpace(s[gt+1:c]) + "\n"
		}
		return -1, -1, ""
	default:
		gt := indexByteFrom(s, '>', i+1)
		return pick(gt >= 0, gt+1, -1), gt + 1, ""
	}
}
func collapseNewlines(s string) string { return reMultiNewline.ReplaceAllString(s, "\n\n") }

var inlineRules = []hRule{{0, []string{"<br"}, nil, "\n", ""}, {1, []string{"<strong", "<b"}, []string{"</strong>", "</b>"}, "**", ""}, {1, []string{"<em", "<i"}, []string{"</em>", "</i>"}, "*", ""}, {1, []string{"<code"}, []string{"</code>"}, "`", ""}, {1, []string{"<del", "<s", "<strike"}, []string{"</del>", "</s>", "</strike>"}, "~~", ""}}
var blockRules = []hRule{{2, []string{"p"}, nil, "", "\n\n"}, {3, nil, nil, "", ""}, {2, []string{"li"}, nil, "- ", "\n"}, {2, []string{"blockquote"}, nil, "> ", ""}, {0, []string{"<hr"}, nil, "\n---\n", ""}}

func inlineTagsFast(s string) string {
	for _, r := range inlineRules {
		s = applyHRule(s, r)
	}
	s = repA(s)
	if indexFoldFrom(s, "<img", 0) >= 0 {
		s = reImgSrcOnly.ReplaceAllString(reImgSrcAlt.ReplaceAllString(reImgAltSrc.ReplaceAllString(s, "$1"), "$2"), "[image]($1)")
	}
	return s
}
func blockTagsFast(s string) string {
	for _, r := range blockRules {
		s = applyHRule(s, r)
	}
	return s
}
func htmlToMarkdown(s string) string {
	if strings.IndexByte(s, '<') < 0 {
		return strings.TrimSpace(collapseNewlines(s))
	}
	if strings.ContainsRune(s, '\u017f') || strings.ContainsRune(s, '\u212a') {
		return htmlToMarkdownSlow(s)
	}
	return strings.TrimSpace(collapseNewlines((applyHRule(blockTagsFast(tablesFast(inlineTagsFast(s))), hRule{kind: 4}))))
}
func htmlToMarkdownSlow(s string) string {
	return strings.TrimSpace(reMultiNewline.ReplaceAllString(reStripHTML.ReplaceAllString(convertBlockTags(convertHTMLTables(convertInlineTags(s))), ""), "\n\n"))
}

var reBr, reStrong, reEm = regexp.MustCompile(`(?is)<br\s*/?>`), regexp.MustCompile(`(?is)<(strong|b)\s*>(.*?)</(strong|b)>`), regexp.MustCompile(`(?is)<(em|i)\s*>(.*?)</(em|i)>`)
var reCode, reDel, reA = regexp.MustCompile(`(?is)<code\s*>(.*?)</code>`), regexp.MustCompile(`(?is)<(del|s|strike)\s*>(.*?)</(del|s|strike)>`), regexp.MustCompile(`(?is)<a\s+[^>]*href=["']([^"']*)["'][^>]*>(.*?)</a>`)
var reImgAltSrc, reImgSrcAlt, reImgSrcOnly = regexp.MustCompile(`(?is)<img\s+[^>]*alt=["']([^"']*)["'][^>]*src=["']([^"']*)["'][^>]*/?>`), regexp.MustCompile(`(?is)<img\s+[^>]*src=["']([^"']*)["'][^>]*alt=["']([^"']*)["'][^>]*/?>`), regexp.MustCompile(`(?is)<img\s+[^>]*src=["']([^"']*)["'][^>]*/?>`)
var reTable, reTr, reTd = regexp.MustCompile(`(?is)<table.*?>(.*?)</table>`), regexp.MustCompile(`(?is)<tr.*?>(.*?)</tr>`), regexp.MustCompile(`(?is)<t[dh].*?>(.*?)</t[dh]>`)
var reP, reHeading, reLi = regexp.MustCompile(`(?is)<p\b[^>]*>(.*?)</p>`), regexp.MustCompile(`(?is)<h[1-6]\b[^>]*>(.*?)</h[1-6]>`), regexp.MustCompile(`(?is)<li\b[^>]*>(.*?)</li>`)
var reBq, reHr, reStripHTML = regexp.MustCompile(`(?is)<blockquote\b[^>]*>(.*?)</blockquote>`), regexp.MustCompile(`(?is)<hr\s*/?>`), regexp.MustCompile(`(?s)<[^>]*>`)
var reMultiNewline, reDetails = regexp.MustCompile(`\n{3,}`), regexp.MustCompile(`(?is)<details.*?>\s*<summary.*?>(.*?)</summary>(.*?)</details>`)

func convertInlineTags(s string) string {
	return reImgSrcOnly.ReplaceAllString(reImgSrcAlt.ReplaceAllString(reImgAltSrc.ReplaceAllString(reA.ReplaceAllString(reDel.ReplaceAllString(reCode.ReplaceAllString(reEm.ReplaceAllString(reStrong.ReplaceAllString(reBr.ReplaceAllString(s, "\n"), "**$2**"), "*$2*"), "`$1`"), "~~$2~~"), "[$2]($1)"), "$1"), "$2"), "[image]($1)")
}
func formatTableRows(a [][]string) string {
	if len(a) == 0 {
		return ""
	}
	maxCols := 0
	for _, row := range a {
		maxCols = max(maxCols, len(row))
	}
	lines, sepLine := make([]string, 0, len(a)+1), "|"+strings.Repeat(" --- |", maxCols)
	for i, row := range a {
		row = append(row, make([]string, maxCols-len(row))...)
		lines = append(lines, pick(maxCols == 1, "• "+row[0], "| "+strings.Join(row[:maxCols], " | ")+" |"))
		lines = appendIf(lines, i == 0 && maxCols != 1, sepLine)
	}
	return strings.Join(lines, "\n")
}
func convertHTMLTables(s string) string {
	return reTable.ReplaceAllStringFunc(s, func(match string) string {
		var rows [][]string
		for _, trMatch := range reTr.FindAllStringSubmatch(match, -1) {
			var cells []string
			for _, tdMatch := range reTd.FindAllStringSubmatch(trMatch[1], -1) {
				cells = append(cells, strings.TrimSpace(tdMatch[1]))
			}
			rows = appendIf(rows, len(cells) > 0, cells)
		}
		return formatTableRows(rows)
	})
}
func convertBlockTags(s string) string {
	s = reP.ReplaceAllString(s, "$1\n\n")
	s = reHeading.ReplaceAllStringFunc(s, func(m string) string {
		if match111 := reHeading.FindStringSubmatch(m); len(match111) > 1 {
			return "\n" + strings.TrimSpace(match111[1]) + "\n"
		}
		return m
	})
	return reHr.ReplaceAllString(reBq.ReplaceAllString(reLi.ReplaceAllString(s, "- $1\n"), "> $1"), "\n---\n")
}
func parseCells(trBody string) []string {
	var cells []string
	for pos := 0; pos < len(trBody); {
		ti := indexByteFrom(trBody, '<', pos)
		if ti < 0 {
			break
		}
		isCell, gt := byteAt(trBody, ti+1)|0x20 == 't' && (byteAt(trBody, ti+2)|0x20 == 'd' || byteAt(trBody, ti+2)|0x20 == 'h'), indexByteFrom(trBody, '>', ti+3)
		cl := findSpecialClose(trBody, "</t", max(gt+1, 0), 1)
		ok := isCell && gt >= 0 && cl >= 0
		cells, pos = appendIf(cells, ok, strings.TrimSpace(subStr(trBody, gt+1, cl))), pick(!isCell, ti+1, pick(ok, cl+5, len(trBody)))
	}
	return cells
}
func parseRows(inner string) [][]string {
	var rows [][]string
	for pos := 0; pos < len(inner); {
		_, bs, be, en := blockEnd(inner, "<tr", "</tr>", pos)
		if en < 0 {
			break
		}
		cells := parseCells(subStr(inner, bs, be))
		if len(cells) > 0 {
			rows = append(rows, cells)
		}
		pos = en
	}
	return rows
}
func tablesFast(s string) string {
	if strings.IndexByte(s, '<') < 0 {
		return s
	}
	r := tagReplacer{src: s}
	for pos := 0; pos < len(s); {
		ts, bs, be, en := blockEnd(s, "<table", "</table>", pos)
		if en < 0 {
			break
		}
		r.cut(ts, en)
		r.b.WriteString(formatTableRows(parseRows(subStr(s, bs, be))))
		pos = en
	}
	return r.done()
}
func isHTab(b byte) bool { return b == ' ' || b == '\t' }
func normalizeHeadingText(a string) string {
	t := strings.TrimLeft(a, " \t")
	h := len(t) - len(strings.TrimLeft(t, "#"))
	valid, rest := len(a)-len(t) <= 3 && h >= 1 && h <= 6 && len(t) > h && isHTab(byteAt(t, h)), strings.TrimLeft(subStr(t, h, len(t)), " \t")
	e := strings.TrimRight(rest, " \t")
	hs := strings.TrimRight(e, "#")
	return pick(!valid || rest == "", a, pick(strings.HasSuffix(e, "#") && hs != "" && isHTab(byteAt(hs, len(hs)-1)), strings.TrimSpace(hs), strings.TrimSpace(rest)))
}
func mapMDLines(s string, a int) string {
	var out strings.Builder
	out.Grow(len(s))
	inFence := false
	for len(s) > 0 {
		idx, sep, sepLen := nextMarkdownLineBreak(s)
		line := subStr(s, 0, pick(idx >= 0, idx, len(s)))
		wasInFence, fence := inFence, isFenceLine(line)
		inFence = pick(fence && wasInFence, false, inFence)
		out.WriteString(pick(a != 0 && !inFence, normalizeHeadingText(line), line))
		out.WriteString(pick(sepLen > 0, pick(a == 1 || inFence, sep, "\n"), ""))
		inFence, s = pick(fence && !wasInFence, true, inFence), subStr(s, pick(idx < 0, len(s), idx+sepLen), len(s))
	}
	return out.String()
}
func normalizeLiteralNewlinesOutsideFences(s string) string { return mapMDLines(s, 0) }
func normalizeMarkdownHeadings(s string) string             { return mapMDLines(s, 1) }
func nextDetailsMatch(s string, a int) (int, int, string, string, bool) {
	for search := max(a, 0); search < len(s); {
		ts := indexFoldFrom(s, "<details", search)
		if ts < 0 {
			return 0, 0, "", "", false
		}
		for gt := indexByteFrom(s, '>', ts+8); gt >= 0; gt = indexByteFrom(s, '>', gt+1) {
			q := skipHTMLSpace(s, gt+1)
			bs := indexByteFrom(s, '>', q+8)
			cs := indexFoldFrom(s, "</summary>", max(bs+1, 0))
			de := indexFoldFrom(s, "</details>", max(cs+10, 0))
			if matchFold(s, q, "<summary") && bs >= 0 && cs >= 0 && de >= 0 {
				return ts, de + 10, subStr(s, bs+1, cs), subStr(s, cs+10, de), true
			}
		}
		search = ts + 1
	}
	return 0, 0, "", "", false
}
func replaceDetailsFast(s string) string {
	if strings.IndexByte(s, '<') < 0 {
		return s
	}
	r := tagReplacer{src: s}
	for pos := 0; pos < len(s); {
		st, en, m1, m2, ok := nextDetailsMatch(s, pos)
		if !ok {
			break
		}
		title, content := (applyHRule(strings.TrimSpace(m1), hRule{kind: 4})), htmlToMarkdown(strings.TrimSpace(m2))
		r.cut(st, en)
		r.b.WriteString("**" + title + "**\n" + content)
		pos = en
	}
	return r.done()
}
func processGithubMarkdownSlow(s string) (text string, foldable string) {
	s = strings.ReplaceAll(normalizeMarkdownHeadings(normalizeLiteralNewlinesOutsideFences(s)), "```mermaid", "```")
	processed := reDetails.ReplaceAllStringFunc(s, func(m string) string {
		if match111 := reDetails.FindStringSubmatch(m); len(match111) > 2 {
			title, content := reStripHTML.ReplaceAllString(strings.TrimSpace(match111[1]), ""), reMultiNewline.ReplaceAllString(htmlToMarkdownSlow(strings.TrimSpace(match111[2])), "\n\n")
			return "**" + title + "**\n" + strings.TrimSpace(content)
		}
		return ""
	})
	return SafeText(strings.TrimSpace(htmlToMarkdownSlow(processed)), 50000), ""
}
func ProcessGithubMarkdown(s string) (text string, foldable string) {
	if s == "" {
		return "", ""
	}
	if strings.ContainsRune(s, '\u017f') || strings.ContainsRune(s, '\u212a') {
		return processGithubMarkdownSlow(s)
	}
	return SafeText(htmlToMarkdown(replaceDetailsFast(strings.ReplaceAll((mapMDLines(s, 2)), "```mermaid", "```"))), 50000), ""
}
func nextMarkdownLineBreak(s string) (int, string, int) {
	bs := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\r':
			return i, pick(byteAt(s, i+1) == '\n', "\r\n", "\r"), pick(byteAt(s, i+1) == '\n', 2, 1)
		case '\n':
			return i, "\n", 1
		case '\\':
			if bs%2 == 0 && byteAt(s, i+1) == 'r' && byteAt(s, i+2) == '\\' && byteAt(s, i+3) == 'n' {
				return i, `\r\n`, 4
			}
			if bs%2 == 0 && byteAt(s, i+1) == 'n' {
				return i, `\n`, 2
			}
		}
		bs = pick(s[i] == '\\', bs+1, 0)
	}
	return -1, "", 0
}
func isFenceLine(a string) bool {
	t := strings.TrimSpace(a)
	return strings.HasPrefix(t, "```") || strings.HasPrefix(t, "~~~")
}
func GetDiffOnlyAdded(a, b string) string {
	if a == "" {
		return b
	}
	oldMap := make(map[string]bool)
	for _, l := range strings.Split(a, "\n") {
		oldMap[l] = true
	}
	var diff []string
	for _, l := range strings.Split(b, "\n") {
		diff = appendIf(diff, !oldMap[l], "+ "+l)
	}
	return strings.Join(diff, "\n")
}
func matchHRefAt(s string, qpos int) (int, string, string) {
	if qpos >= len(s) || (s[qpos] != '"' && s[qpos] != '\'') {
		return -1, "", ""
	}
	cEnd := qpos + 1
	for cEnd < len(s) && s[cEnd] != '"' && s[cEnd] != '\'' {
		cEnd++
	}
	gt2 := indexByteFrom(s, '>', min(cEnd+1, len(s)))
	aClose := indexFoldFrom(s, "</a>", max(gt2+1, 0))
	ok := cEnd < len(s) && gt2 >= 0 && aClose >= 0
	return pick(ok, aClose+4, -1), subStr(s, qpos+1, cEnd), subStr(s, gt2+1, aClose)
}
func repA(s string) string {
	if strings.IndexByte(s, '<') < 0 {
		return s
	}
	r := tagReplacer{src: s}
	for pos := 0; pos < len(s); {
		i := indexByteFrom(s, '<', pos)
		if i < 0 || !matchFold(s, i, "<a") || !isHTMLSpace(byteAt(s, i+2)) {
			pos = pick(i < 0, len(s), i+1)
			continue
		}
		firstGt := indexByteFrom(s, '>', i+2)
		if firstGt < 0 {
			break
		}
		var hs [17]int
		nh := 0
		for h := i + 3; h+5 <= firstGt && nh < len(hs); {
			p := indexFoldFrom(s, "href=", h)
			if p < 0 || p+5 > firstGt {
				break
			}
			hs[nh], nh, h = p, nh+1, p+1
		}
		if nh == len(hs) {
			if m := reA.FindStringSubmatchIndex(s[i:]); len(m) == 6 && m[0] == 0 {
				r.cut(i, i+m[1])
				r.b.WriteString("[" + s[i+m[4]:i+m[5]] + "](" + s[i+m[2]:i+m[3]] + ")")
				pos = i + m[1]
				continue
			}
		} else {
			matched := false
			for k := nh - 1; k >= 0 && !matched; k-- {
				end, href, label := matchHRefAt(s, hs[k]+5)
				if end >= 0 {
					r.cut(i, end)
					r.b.WriteString("[" + label + "](" + href + ")")
					pos, matched = end, true
				}
			}
			if matched {
				continue
			}
		}
		pos = i + 1
	}
	return r.done()
}

var coAuthorRegex = regexp.MustCompile(`(?im)^Co-authored-by:\s*(.+?)\s*[<＜](.+?)[>＞]`)

type AuthorInfo struct {
	Name, Login, Avatar string
}

func matchFold(s string, i int, sub string) bool {
	ok := i >= 0 && i+len(sub) <= len(s)
	for k := 0; ok && k < len(sub); k++ {
		b, c := s[i+k], sub[k]
		ok = (c >= 'a' && c <= 'z' && b|0x20 == c) || ((c < 'a' || c > 'z') && b == c)
	}
	return ok
}
func indexFoldFrom(s, sub string, from int) int {
	if len(sub) == 0 {
		return min(max(from, 0), len(s))
	}
	from = min(max(from, 0), len(s))
	n, c0 := len(sub), sub[0]
	two := boolStr(c0 >= 'a' && c0 <= 'z', string([]byte{c0, c0 - 32}), string([]byte{c0}))
	for from+n <= len(s) {
		idx := strings.IndexAny(s[from:len(s)-n+1], two)
		if idx < 0 || matchFold(s, from+idx, sub) {
			return pick(idx >= 0, from+idx, -1)
		}
		from += idx + 1
	}
	return -1
}
func coLoginFrom(a, b string) string {
	local, _, _ := strings.Cut(b, "@")
	login := local[strings.LastIndexByte(local, '+')+1:]
	login = pick(!strings.HasSuffix(b, "@users.noreply.github.com"), "", login)
	login = pick(login == "" && !strings.Contains(a, " "), a, login)
	return pick(login != "", login, pick(strings.Contains(b, "@anthropic.com"), "Claude", pick(strings.Contains(b, "@openai.com"), "ChatGPT", pick(strings.Contains(b, "bot") || strings.Contains(a, "Bot"), "bot", ""))))
}
func parseCoAuthors(a string) []AuthorInfo {
	if indexFoldFrom(a, "co-authored-by:", 0) < 0 || (!strings.Contains(a, "<") && !strings.Contains(a, "＜")) {
		return nil
	}
	var authors []AuthorInfo
	for _, m := range coAuthorRegex.FindAllStringSubmatch(a, -1) {
		name, email := strings.TrimSpace(m[1]), strings.TrimSpace(m[2])
		login := coLoginFrom(name, email)
		authors = append(authors, AuthorInfo{Name: name, Login: login, Avatar: pick(login != "", "https://avatars.githubusercontent.com/"+login, "")})
	}
	return authors
}
func pick[T any](c bool, a, b T) T {
	if c {
		return a
	}
	return b
}
func appendIf[T any](s []T, c bool, v T) []T   { return append(s, pick(c, []T{v}, nil)...) }
func appSlice[T any](s []T, c bool, v []T) []T { return append(s, pick(c, v, nil)...) }
