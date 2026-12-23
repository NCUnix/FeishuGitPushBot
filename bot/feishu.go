package bot

import (
	"bytes"
	"context"
	"crypto/md5"
	"fmt"
	gojson "github.com/goccy/go-json"
	lark "github.com/larksuite/oapi-sdk-go/v3"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
	"io"
	"resty.dev/v3"
	"strconv"
	"strings"
	"sync"
	"time"
)

var httpClient = resty.New().SetTimeout(30 * time.Second).SetRetryCount(2).SetRetryWaitTime(2 * time.Second)
var larkClient *lark.Client
var larkOnce sync.Once

func GetLarkClient() *lark.Client {
	larkOnce.Do(func() { larkClient = lark.NewClient(C.Feishu.AppID, C.Feishu.AppSecret) })
	return larkClient
}
func GetImageKey(ctx context.Context, url string) string {
	if url == "" || DB == nil {
		return ""
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var cache ImageCache
	if err := DB.NewSelect().Model(&cache).Where("url = ?", url).Scan(ctx); err == nil {
		return cache.ImgKey
	}
	return ""
}
func syncUploadImage(ctx context.Context, url string) string {
	imageRes, err := httpClient.R().SetContext(ctx).Get(url)
	if err != nil || imageRes == nil || imageRes.IsStatusFailure() {
		return ""
	}
	defer imageRes.Body.Close()
	imgData, err := io.ReadAll(imageRes.Body)
	if err != nil || len(imgData) == 0 {
		return ""
	}
	newHash := fmt.Sprintf("%x", md5.Sum(imgData))
	if DB != nil {
		var old ImageCache
		if err := DB.NewSelect().Model(&old).Where("url = ?", url).Scan(ctx); err == nil && old.Hash == newHash && old.ImgKey != "" {
			_, _ = DB.NewUpdate().Model(&old).Set("updated_at = ?", time.Now()).WherePK().Exec(context.Background())
			return old.ImgKey
		}
	}
	client := GetLarkClient()
	var resp *larkim.CreateImageResp
	for i := 0; i < 3; i++ {
		if ctx.Err() != nil {
			return ""
		}
		uploadCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		resp, err = client.Im.Image.Create(uploadCtx, larkim.NewCreateImageReqBuilder().Body(larkim.NewCreateImageReqBodyBuilder().ImageType(larkim.CreateImageImageTypeMessage).Image(bytes.NewReader(imgData)).Build()).Build())
		cancel()
		if err == nil && resp != nil && resp.Success() {
			break
		}
		select {
		case <-ctx.Done():
			return ""
		case <-time.After(time.Duration(i+1) * time.Second):
		}
	}
	if err != nil || resp == nil || !resp.Success() || resp.Data == nil || resp.Data.ImageKey == nil {
		return ""
	}
	imgKey := *resp.Data.ImageKey
	if DB != nil {
		cache := ImageCache{URL: url, ImgKey: imgKey, Hash: newHash, UpdatedAt: time.Now()}
		_, _ = DB.NewInsert().Model(&cache).On("CONFLICT (url) DO UPDATE").Set("img_key = EXCLUDED.img_key").Set("hash = EXCLUDED.hash").Set("updated_at = EXCLUDED.updated_at").Exec(context.Background())
	}
	return imgKey
}
func SendToChat(chatID string, card *Card) (string, error) {
	if chatID = firstNonEmptyStr(chatID, C.Feishu.ChatID); chatID == "" {
		return "", fmt.Errorf("target chat ID (CHAT_ID) not specified")
	}
	return sendMessage(chatID, "", card)
}
func UpdateMessage(messageID string, card *Card) error {
	content, client := card.String(), GetLarkClient()
	req := larkim.NewPatchMessageReqBuilder().MessageId(messageID).Body(larkim.NewPatchMessageReqBodyBuilder().Content(content).Build()).Build()
	_, err := retryLarkMessage("update", func(ctx context.Context) (larkCallResult, error) {
		resp, err := client.Im.Message.Patch(ctx, req)
		if resp == nil {
			return larkCallResult{}, err
		}
		return larkCallResult{code: resp.Code, msg: resp.Msg, hasResp: true, ok: resp.Success()}, err
	})
	return err
}
func ReplyToMessage(a string, card *Card) (string, error) { return sendMessage("", a, card) }
func sendMessage(chatID, parentID string, card *Card) (string, error) {
	client := GetLarkClient()
	if parentID != "" {
		req := larkim.NewReplyMessageReqBuilder().MessageId(parentID).Body(larkim.NewReplyMessageReqBodyBuilder().MsgType(larkim.MsgTypeInteractive).Content(card.String()).ReplyInThread(true).Build()).Build()
		return retryLarkMessage("reply", func(ctx context.Context) (larkCallResult, error) {
			resp, err := client.Im.Message.Reply(ctx, req)
			if resp == nil {
				return larkCallResult{}, err
			}
			id, ok := "", resp.Success() && resp.Data != nil && resp.Data.MessageId != nil
			if ok {
				id = *resp.Data.MessageId
			}
			return larkCallResult{code: resp.Code, msg: resp.Msg, id: id, hasResp: true, ok: ok}, err
		})
	}
	if chatID = firstNonEmptyStr(chatID, C.Feishu.ChatID); chatID == "" {
		return "", fmt.Errorf("target chat ID (CHAT_ID) not specified")
	}
	req := larkim.NewCreateMessageReqBuilder().ReceiveIdType(larkim.CreateMessageV1ReceiveIDTypeChatId).Body(larkim.NewCreateMessageReqBodyBuilder().ReceiveId(chatID).MsgType(larkim.MsgTypeInteractive).Content(card.String()).Build()).Build()
	return retryLarkMessage("send", func(ctx context.Context) (larkCallResult, error) {
		resp, err := client.Im.Message.Create(ctx, req)
		if resp == nil {
			return larkCallResult{}, err
		}
		id, ok := "", resp.Success() && resp.Data != nil && resp.Data.MessageId != nil
		if ok {
			id = *resp.Data.MessageId
		}
		return larkCallResult{code: resp.Code, msg: resp.Msg, id: id, hasResp: true, ok: ok}, err
	})
}

type larkCallResult struct {
	code        int
	msg, id     string
	hasResp, ok bool
}

func retryLarkMessage(kind string, call func(context.Context) (larkCallResult, error)) (string, error) {
	var last larkCallResult
	var lastErr error
	for i := 0; i < 3; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		last, lastErr = call(ctx)
		cancel()
		if lastErr == nil && last.ok {
			return last.id, nil
		}
		time.Sleep(time.Duration(i+1) * 2 * time.Second)
	}
	if lastErr != nil {
		return "", lastErr
	}
	if last.hasResp && (last.code != 0 || kind == "update") {
		return "", fmt.Errorf("%s message failed code=%d msg=%s", kind, last.code, last.msg)
	}
	return "", fmt.Errorf("%s message failed: resp is nil or data is nil", kind)
}

type Card struct {
	Schema string      `json:"schema"`
	Config *CardConfig `json:"config,omitempty"`
	Header *CardHeader `json:"header,omitempty"`
	Body   *CardBody   `json:"body,omitempty"`
}
type CardConfig struct {
	EnableForward bool `json:"enable_forward"`
	UpdateMulti   bool `json:"update_multi"`
}
type CardHeader struct {
	Title    CardText  `json:"title"`
	Template string    `json:"template,omitempty"`
	Subtitle *CardText `json:"subtitle,omitempty"`
}
type CardBody struct {
	Elements []any `json:"elements"`
}
type CardText struct {
	Tag     string `json:"tag"`
	Content string `json:"content"`
}
type ActionButton struct {
	Text, URL, Type string
	Disabled        bool
}
type cardMarkdownLine struct{ text, sep string }

const markdownVisibleLines = 5
const markdownMinFoldedLines = 5

func NewCard() *Card {
	return &Card{Schema: "2.0", Config: &CardConfig{EnableForward: true, UpdateMulti: true}, Header: &CardHeader{}, Body: &CardBody{Elements: []any{}}}
}
func (c *Card) String() string { b, _ := gojson.Marshal(c); return string(b) }
func (c *Card) addEl(el any)   { c.Body.Elements = append(c.Body.Elements, el) }
func (c *Card) AddDivider()    { c.addEl(map[string]any{"tag": "hr", "margin": "4px 0px"}) }
func (c *Card) addSizedMD(s, size string) {
	c.addEl(map[string]any{"tag": "markdown", "content": escapeCodeHTML(s), "text_size": size})
}
func (c *Card) AddMarkdown(content string) {
	visible, folded, foldedLines := splitMarkdownForCard(content)
	c.addEl(map[string]any{"tag": "markdown", "content": escapeCodeHTML(visible)})
	if folded != "" {
		c.AddCollapsiblePanel("📝 展开查看其余 "+strconv.Itoa(foldedLines)+" 行", folded)
	}
}
func (c *Card) AddMarkdownWithSize(content string, size string) { c.addSizedMD(content, size) }
func (c *Card) AddCollapsiblePanel(title, content string) {
	c.Body.Elements = append(c.Body.Elements, map[string]any{"tag": "collapsible_panel", "expanded": false, "header": map[string]any{"title": map[string]string{"tag": "lark_md", "content": escapeCodeHTML(firstNonEmptyStr(title, "📝 展开查看完整内容"))}}, "elements": []any{map[string]any{"tag": "markdown", "content": escapeCodeHTML(content)}}, "border": map[string]any{"color": "grey", "corner_radius": "4px"}})
}
func (c *Card) AddActions(layout string, buttons ...ActionButton) {
	if len(buttons) == 0 {
		return
	}
	if len(buttons) == 1 {
		c.Body.Elements = append(c.Body.Elements, buttons[0].ToMap(0))
		return
	}
	columns := make([]any, len(buttons))
	for i, b := range buttons {
		columns[i] = NewColumn("weighted", 1, "center", b.ToMap(i))
	}
	flexMode := firstNonEmptyStr(map[int]string{2: "bisect", 3: "trisect"}[len(buttons)], "flow")
	c.AddColumnSet(flexMode, "small", columns...)
}
func (b *ActionButton) ToMap(index int) map[string]any {
	btn := map[string]any{"tag": "button", "element_id": "btn_" + b.Type + "_" + strconv.Itoa(index), "text": map[string]string{"tag": "plain_text", "content": b.Text}, "type": b.Type, "size": "small"}
	if b.URL != "" {
		btn["behaviors"] = []any{map[string]any{"type": "open_url", "default_url": b.URL}}
		btn["hover_tips"] = map[string]string{"tag": "plain_text", "content": b.URL}
	}
	if b.Disabled {
		btn["disabled"] = true
	}
	return btn
}
func (c *Card) AddNote(content string) {
	if content != "" {
		c.addSizedMD(content, "notation")
	}
}
func (c *Card) AddColumnSet(flexMode string, horizontalSpacing string, columns ...any) {
	c.Body.Elements = append(c.Body.Elements, map[string]any{"tag": "column_set", "flex_mode": firstNonEmptyStr(flexMode, "none"), "horizontal_spacing": firstNonEmptyStr(horizontalSpacing, "small"), "columns": columns})
}
func NewColumn(width string, weight int, verticalAlign string, elements ...any) map[string]any {
	col := map[string]any{"tag": "column", "width": width, "elements": elements}
	if weight > 0 {
		col["weight"] = weight
	}
	if verticalAlign != "" {
		col["vertical_align"] = verticalAlign
	}
	return col
}
func NewImageElement(imgKey string, altText string, customWidth int, mode string) map[string]any {
	el := map[string]any{"tag": "img", "img_key": imgKey, "mode": mode, "alt": map[string]string{"tag": "plain_text", "content": altText}}
	if customWidth > 0 {
		el["custom_width"] = customWidth
	}
	return el
}
func NewMarkdownElement(s string) map[string]any {
	return map[string]any{"tag": "markdown", "content": s}
}
func (c *Card) AddImage(k, t, m string) { c.addEl(NewImageElement(k, t, 0, m)) }
func fenceMarker(t string) (string, bool) {
	if len(t) < 3 || (t[0] != '`' && t[0] != '~') {
		return "", false
	}
	n := 1
	for n < len(t) && t[n] == t[0] {
		n++
	}
	return t[:n], n >= 3
}
func joinTrimCardLines(lines []cardMarkdownLine) string {
	for len(lines) > 0 && strings.TrimSpace(lines[0].text) == "" {
		lines = lines[1:]
	}
	for len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1].text) == "" {
		lines = lines[:len(lines)-1]
	}
	var b strings.Builder
	for i, l := range lines {
		b.WriteString(l.text)
		if i < len(lines)-1 {
			b.WriteString(l.sep)
		}
	}
	return b.String()
}

type cardLineScanner struct {
	rest, fenceMarker string
	inFence           bool
}

func (s *cardLineScanner) next() (cardMarkdownLine, bool) {
	if s.rest == "" {
		return cardMarkdownLine{}, false
	}
	var line cardMarkdownLine
	if s.inFence {
		if nl := strings.IndexByte(s.rest, '\n'); nl >= 0 {
			line, s.rest = cardMarkdownLine{strings.TrimSuffix(s.rest[:nl], "\r"), "\n"}, s.rest[nl+1:]
		} else {
			line, s.rest = cardMarkdownLine{text: s.rest}, ""
		}
	} else if idx, isBR := scanCardHardBreak(s.rest); idx >= 0 {
		if isBR {
			line, s.rest = cardMarkdownLine{strings.TrimSuffix(s.rest[:idx], "\r"), "<br>"}, s.rest[idx+4:]
		} else {
			line, s.rest = cardMarkdownLine{strings.TrimSuffix(s.rest[:idx], "\r"), "\n"}, s.rest[idx+1:]
		}
	} else {
		line, s.rest = cardMarkdownLine{text: s.rest}, ""
	}
	if line.sep == "\n" {
		t := strings.TrimSpace(line.text)
		if m, ok := fenceMarker(t); ok {
			if !s.inFence {
				s.inFence, s.fenceMarker = true, m
			} else if strings.HasPrefix(t, s.fenceMarker) {
				s.inFence, s.fenceMarker = false, ""
			}
		}
	}
	return line, true
}
func minIndexByte(s string, cur int, b byte) int {
	n := pick(cur >= 0, min(len(s), max(cur, 0)), len(s))
	idx := strings.IndexByte(s[:n], b)
	return pick(idx >= 0, idx, cur)
}
func scanCardHardBreak(content string) (int, bool) {
	inCode, delimLen := false, 0
	for i := 0; i < len(content); {
		end := min(i+1024, len(content))
		w := content[i:end]
		p := minIndexByte(w, -1, '<')
		p = minIndexByte(w, p, '\n')
		p = minIndexByte(w, p, '\\')
		p = minIndexByte(w, p, '`')
		if p < 0 {
			i = end
			continue
		}
		pos := i + p
		switch content[pos] {
		case '\n':
			return pos, false
		case '\\':
			if pos+1 < len(content) {
				if content[pos+1] == '\n' {
					return pos + 1, false
				}
				i = pos + 2
			} else {
				i = pos + 1
			}
		case '`':
			run := 1
			for pos+run < len(content) && content[pos+run] == '`' {
				run++
			}
			if !inCode {
				inCode, delimLen = true, run
			} else if run == delimLen {
				inCode, delimLen = false, 0
			}
			i = pos + run
		case '<':
			if !inCode && pos+3 < len(content) && content[pos+1] == 'b' && content[pos+2] == 'r' && content[pos+3] == '>' {
				return pos, true
			}
			i = pos + 1
		}
	}
	return -1, false
}
func splitCardMarkdown(content string) []cardMarkdownLine {
	if content == "" {
		return nil
	}
	capHint := 16
	if len(content) > 2048 {
		capHint = strings.Count(content, "<br>") + strings.Count(content, "\n") + 1
	}
	lines, s := make([]cardMarkdownLine, 0, capHint), cardLineScanner{rest: content}
	for {
		line, ok := s.next()
		if !ok {
			return lines
		}
		lines = append(lines, line)
	}
}

type cardJoinRange struct {
	firstStart, lastEnd int
	rawOK, pendingOK    bool
	started             bool
}

func (r *cardJoinRange) add(start, end, nextStart int, sep string, nonEmpty bool) {
	gapOK := nextStart-end == len(sep)
	if !r.started {
		if !nonEmpty {
			return
		}
		r.started, r.firstStart, r.rawOK = true, start, true
	} else if !nonEmpty {
		r.pendingOK = r.pendingOK && gapOK
		return
	} else {
		r.rawOK = r.rawOK && r.pendingOK
	}
	r.lastEnd, r.pendingOK = end, gapOK
}
func splitMarkdownForCard(content string) (visible, folded string, foldedLines int) {
	sc := cardLineScanner{rest: content}
	var visRange, foldRange cardJoinRange
	cutDone, visFenceActive := false, false
	visOpening, visMarker := "", ""
	visEff, cutIdx := 0, 0
	for sc.rest != "" {
		before := len(sc.rest)
		line, _ := sc.next()
		start, nextStart := len(content)-before, len(content)-len(sc.rest)
		end, t := start+len(line.text), strings.TrimSpace(line.text)
		m, fence := fenceMarker(t)
		if !cutDone {
			cutIdx++
			visRange.add(start, end, nextStart, line.sep, t != "")
			if fence {
				if !visFenceActive {
					visOpening, visMarker, visFenceActive = t, m, true
				} else if strings.HasPrefix(t, visMarker) {
					visOpening, visMarker, visFenceActive = "", "", false
				}
			}
			if t != "" && !fence {
				visEff++
				if visEff == markdownVisibleLines {
					cutDone = true
				}
			}
			continue
		}
		foldRange.add(start, end, nextStart, line.sep, t != "")
		if t != "" && !fence {
			foldedLines++
		}
	}
	if !cutDone || foldedLines < markdownMinFoldedLines {
		return content, "", 0
	}
	if !visRange.rawOK || !foldRange.rawOK {
		all := splitCardMarkdown(content)
		if !visRange.rawOK {
			visible = joinTrimCardLines(all[:cutIdx])
		}
		if !foldRange.rawOK {
			folded = joinTrimCardLines(all[cutIdx:])
		}
	}
	if visRange.rawOK {
		visible = content[visRange.firstStart:visRange.lastEnd]
	}
	if foldRange.rawOK {
		folded = content[foldRange.firstStart:foldRange.lastEnd]
	}
	if visFenceActive {
		return visible + "\n" + visMarker, visOpening + "\n" + folded, foldedLines
	}
	return visible, folded, foldedLines
}
