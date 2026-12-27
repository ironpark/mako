package acpbridge

import (
	"bytes"
	"encoding/base64"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/ironpark/acp-go/acp1"
	"github.com/ironpark/acp-go/acp2"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/acp"
	"github.com/ironpark/mako/internal/sys/homefs"
	"github.com/ironpark/mako/internal/sys/sandbox"
	"github.com/ironpark/mako/internal/wire/corewire"
	"github.com/ironpark/mako/internal/wire/protocol"
)

const (
	acpMaxPromptCandidates    = 32
	acpMaxPromptAttachments   = 8
	acpMaxPromptImageBytes    = 8 << 20
	acpMaxPromptResourceBytes = 256 << 10
	acpMaxPromptTotalBytes    = 16 << 20
)

// A prompt with all the attachments it may have, in base64, fits a message to
// the core with room for its text; this does not compile when it does not.
const _ = uint(corewire.MaxRPCLine - (acpMaxPromptTotalBytes+2)/3*4 - (4 << 20))

type acpPromptAttachment struct {
	path     string
	name     string
	uri      string
	mimeType string
	size     int64
	isImage  bool
	isText   bool
	data     []byte
	text     string
}

func (b *Bridge) promptCapabilities() (supportsImage, supportsEmbedded bool) {
	if b.agent == nil {
		return false, false
	}
	if b.agent.V2 != nil {
		p := b.agent.V2Init.GetCapabilities().GetSession().GetPrompt()
		if p == nil {
			return false, false
		}
		return p.GetImage() != nil, p.GetEmbeddedContext() != nil
	}
	if b.agent.V1 != nil {
		p := b.agent.V1Init.GetAgentCapabilities().GetPromptCapabilities()
		if p == nil {
			return false, false
		}
		return p.GetImage(), p.GetEmbeddedContext()
	}
	return false, false
}

// buildPromptBlocks turns a prompt string into ACP v1/v2 content blocks.
// When resolveAttachments is true (human composer prompts), existing image and
// file path references inside allowed roots are attached as structured ACP
// ContentBlockImage / ContentBlockResource / ContentBlockResourceLink blocks
// respecting the agent's advertised PromptCapabilities.
func (b *Bridge) buildV1PromptBlocks(text string, resolveAttachments bool) ([]acp1.ContentBlock, []string) {
	blocks := []acp1.ContentBlock{acp1.TextBlock(text)}
	if !resolveAttachments {
		return blocks, nil
	}
	supportsImage, supportsEmbedded := b.promptCapabilities()
	atts := b.resolvePromptAttachments(text, supportsImage, supportsEmbedded)
	if len(atts) == 0 {
		return blocks, nil
	}
	var userImages []string
	for _, att := range atts {
		if att.isImage {
			userImages = append(userImages, att.path)
			if supportsImage && len(att.data) > 0 {
				uri := att.uri
				blocks = append(blocks, acp1.NewContentBlock(acp1.ContentBlockImage{
					Data:     base64.StdEncoding.EncodeToString(att.data),
					MIMEType: att.mimeType,
					URI:      &uri,
				}))
				continue
			}
		} else if att.isText && supportsEmbedded {
			mimeStr := att.mimeType
			var mimePtr *string
			if mimeStr != "" {
				mimePtr = &mimeStr
			}
			res, err := acp1.NewEmbeddedResourceResource(acp1.TextResourceContents{
				URI:      att.uri,
				MIMEType: mimePtr,
				Text:     att.text,
			})
			if err == nil {
				blocks = append(blocks, acp1.NewContentBlock(acp1.ContentBlockResource{
					Resource: res,
				}))
				continue
			}
		}
		var mimePtr *string
		if att.mimeType != "" {
			m := att.mimeType
			mimePtr = &m
		}
		size := att.size
		blocks = append(blocks, acp1.NewContentBlock(acp1.ContentBlockResourceLink{
			Name:     att.name,
			URI:      att.uri,
			MIMEType: mimePtr,
			Size:     &size,
		}))
	}
	return blocks, userImages
}

func (b *Bridge) buildV2PromptBlocks(text string, resolveAttachments bool) ([]acp2.ContentBlock, []string) {
	blocks := []acp2.ContentBlock{acp2.TextBlock(text)}
	if !resolveAttachments {
		return blocks, nil
	}
	supportsImage, supportsEmbedded := b.promptCapabilities()
	atts := b.resolvePromptAttachments(text, supportsImage, supportsEmbedded)
	if len(atts) == 0 {
		return blocks, nil
	}
	var userImages []string
	for _, att := range atts {
		if att.isImage {
			userImages = append(userImages, att.path)
			if supportsImage && len(att.data) > 0 {
				uri := att.uri
				blocks = append(blocks, acp2.NewContentBlock(acp2.ContentBlockImage{
					Data:     base64.StdEncoding.EncodeToString(att.data),
					MIMEType: acp2.MediaType(att.mimeType),
					URI:      &uri,
				}))
				continue
			}
		} else if att.isText && supportsEmbedded {
			var mimePtr *acp2.MediaType
			if att.mimeType != "" {
				m := acp2.MediaType(att.mimeType)
				mimePtr = &m
			}
			res, err := acp2.NewEmbeddedResourceResource(acp2.TextResourceContents{
				URI:      att.uri,
				MIMEType: mimePtr,
				Text:     att.text,
			})
			if err == nil {
				blocks = append(blocks, acp2.NewContentBlock(acp2.ContentBlockResource{
					Resource: res,
				}))
				continue
			}
		}
		var mimePtr *acp2.MediaType
		if att.mimeType != "" {
			m := acp2.MediaType(att.mimeType)
			mimePtr = &m
		}
		var sizePtr *uint64
		if att.size >= 0 {
			sz := uint64(att.size)
			sizePtr = &sz
		}
		blocks = append(blocks, acp2.NewContentBlock(acp2.ContentBlockResourceLink{
			Name:     att.name,
			URI:      att.uri,
			MIMEType: mimePtr,
			Size:     sizePtr,
		}))
	}
	return blocks, userImages
}

func (b *Bridge) resolvePromptAttachments(text string, wantImageData, wantEmbeddedText bool) []acpPromptAttachment {
	tokens := extractPromptPathCandidates(text)
	if len(tokens) == 0 {
		return nil
	}

	makoDir, err := b.runtime().GetConfigDir()
	if err != nil || makoDir == "" {
		return nil
	}
	denied := []string{makoDir}
	var stageDir string
	if sr, serr := b.runtime().GetStageRoot(); serr == nil && sr != "" {
		stageDir = resolveACPPath(filepath.Clean(sr))
	}
	if runDir, rerr := b.runtime().GetRunDir(); rerr == nil && runDir != "" {
		denied = append(denied, runDir)
	}
	if sbBase, serr := homefs.SandboxBase(); serr == nil && sbBase != "" {
		denied = append(denied, sbBase)
	}
	if userHome, herr := os.UserHomeDir(); herr == nil && userHome != "" {
		denied = append(denied, filepath.Join(userHome, ".ssh"))
	}

	rawClipDir := filepath.Clean(filepath.Join(os.TempDir(), "mako-clipboard"))
	clipDir := ""
	if checkClipDirSafe(rawClipDir) {
		clipDir = resolveACPPath(rawClipDir)
	}
	imgDir := resolveACPPath(filepath.Clean(agent.ImageDir()))

	workspaceRoots := make([]string, 0, len(b.roots))
	for _, r := range b.roots {
		if r != "" {
			workspaceRoots = append(workspaceRoots, resolveACPPath(filepath.Clean(r)))
		}
	}

	seen := map[string]bool{}
	budget := acpMaxPromptTotalBytes
	var out []acpPromptAttachment

	if len(tokens) > acpMaxPromptCandidates {
		tokens = tokens[:acpMaxPromptCandidates]
	}
	for _, tok := range tokens {
		if len(out) >= acpMaxPromptAttachments {
			break
		}
		att, ok := b.inspectPromptAttachment(
			tok, workspaceRoots, stageDir, clipDir, imgDir, denied,
			wantImageData, wantEmbeddedText, seen, &budget,
		)
		if ok {
			out = append(out, att)
		}
	}
	return out
}

func (b *Bridge) inspectPromptAttachment(
	rawTok string,
	workspaceRoots []string,
	stageDir, clipDir, imgDir string,
	denied []string,
	wantImageData, wantEmbeddedText bool,
	seen map[string]bool,
	budget *int,
) (acpPromptAttachment, bool) {
	cand := rawTok
	if !filepath.IsAbs(cand) {
		if b.project == "" {
			return acpPromptAttachment{}, false
		}
		cand = filepath.Join(b.project, cand)
	}
	clean := filepath.Clean(cand)
	resolved := resolveACPPath(clean)
	if seen[resolved] {
		return acpPromptAttachment{}, false
	}

	// Allow Mako's own stageDir even when stageRoot falls back under runDir,
	// while denying all other sensitive Mako/run/sandbox/SSH paths.
	inStage := stageDir != "" && homefs.Within(clean, stageDir) && homefs.Within(resolved, stageDir)
	if !inStage {
		for _, d := range denied {
			if homefs.Within(clean, d) || homefs.Within(resolved, d) {
				return acpPromptAttachment{}, false
			}
		}
	}

	isImgExt := isACPImageExt(resolved)
	var matchedRoot string
	var openTarget = resolved
	allowNonImage := false
	switch {
	case inStage:
		matchedRoot = stageDir
		allowNonImage = true
	case clipDir != "" && homefs.Within(clean, clipDir) && homefs.Within(resolved, clipDir):
		if !isImgExt {
			return acpPromptAttachment{}, false
		}
		matchedRoot = clipDir
	case imgDir != "" && homefs.Within(clean, imgDir) && homefs.Within(resolved, imgDir):
		if !isImgExt {
			return acpPromptAttachment{}, false
		}
		matchedRoot = imgDir
	default:
		cleanInWorkspace := false
		for _, r := range workspaceRoots {
			if homefs.Within(clean, r) {
				cleanInWorkspace = true
				if homefs.Within(resolved, r) {
					matchedRoot = r
					allowNonImage = true
				}
				break
			}
		}
		// Unsandboxed sessions may reference explicit absolute local image files
		// outside the workspace (e.g. Desktop screenshots) ONLY when the path is
		// absolute, did not originate from inside a workspace root (preventing
		// in-workspace symlink escapes), and contains no symlinks (clean == resolved).
		if matchedRoot == "" && !cleanInWorkspace && b.box == nil && isImgExt && filepath.IsAbs(rawTok) && clean == resolved {
			matchedRoot = filepath.Dir(clean)
			openTarget = clean
		}
	}
	if matchedRoot == "" {
		return acpPromptAttachment{}, false
	}
	if !isImgExt && !allowNonImage {
		return acpPromptAttachment{}, false
	}

	relPath, err := filepath.Rel(matchedRoot, openTarget)
	if err != nil {
		return acpPromptAttachment{}, false
	}
	relPath = filepath.Clean(relPath)
	if relPath == "." || relPath == ".." || strings.HasPrefix(relPath, ".."+string(filepath.Separator)) || filepath.IsAbs(relPath) {
		return acpPromptAttachment{}, false
	}

	// Enforce Mako permission deny and ask policies (fail closed on implicit reads).
	if err := b.evaluateStrictFSPolicy("prompt/attachment", protocol.ToolRead, resolved); err != nil {
		return acpPromptAttachment{}, false
	}

	root, err := os.OpenRoot(matchedRoot)
	if err != nil {
		return acpPromptAttachment{}, false
	}
	defer root.Close()

	dir, base := filepath.Split(relPath)
	leafDir, err := sandbox.OpenConfinedDir(root, dir, sandbox.ConfinedDirOptions{
		CreateDirs: false,
	})
	if err != nil {
		return acpPromptAttachment{}, false
	}
	defer leafDir.Close()

	linfo, err := leafDir.Lstat(base)
	if err != nil || linfo.Mode()&fs.ModeSymlink != 0 || checkRegularNoHardlink(linfo) != nil {
		return acpPromptAttachment{}, false
	}

	f, err := openRootReadNonBlock(leafDir, base)
	if err != nil {
		return acpPromptAttachment{}, false
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil || !os.SameFile(linfo, fi) || checkRegularNoHardlink(fi) != nil {
		return acpPromptAttachment{}, false
	}

	seen[resolved] = true
	att := acpPromptAttachment{
		path: resolved,
		name: filepath.Base(resolved),
		uri:  acpFileURI(resolved),
		size: fi.Size(),
	}

	if isImgExt {
		att.isImage = true
		maxRead := min(acpMaxPromptImageBytes, *budget)
		if wantImageData && maxRead > 0 && fi.Size() > 0 && fi.Size() <= int64(maxRead) {
			raw, rerr := io.ReadAll(io.LimitReader(f, int64(maxRead)+1))
			if rerr == nil && len(raw) > 0 && len(raw) <= maxRead {
				if mimeType := detectACPImageMIME(raw); mimeType != "" {
					att.mimeType = mimeType
					att.data = raw
					*budget -= len(raw)
					return att, true
				}
			}
		}
		// Still confirm image MIME via header sniff so non-image files with
		// renamed extensions aren't recorded as images.
		var sniff [512]byte
		n, _ := io.ReadFull(f, sniff[:])
		if n == 0 {
			return acpPromptAttachment{}, false
		}
		mimeType := detectACPImageMIME(sniff[:n])
		if mimeType == "" {
			return acpPromptAttachment{}, false
		}
		att.mimeType = mimeType
		return att, true
	}

	att.mimeType = acpFileMIME(resolved)
	maxRead := min(acpMaxPromptResourceBytes, *budget)
	if wantEmbeddedText && maxRead > 0 && fi.Size() >= 0 && fi.Size() <= int64(maxRead) {
		raw, rerr := io.ReadAll(io.LimitReader(f, int64(maxRead)+1))
		if rerr == nil && len(raw) <= maxRead && isACPTextBytes(raw) {
			att.isText = true
			att.text = string(raw)
			if att.mimeType == "" {
				att.mimeType = "text/plain"
			}
			*budget -= len(raw)
		}
	}
	return att, true
}

// extractPromptPathCandidates parses shell-style tokens (including single-quoted
// paths with '\” escapes produced by Mako's composer shellQuote) and returns
// tokens that look like local file paths. Mid-word apostrophes (e.g. "Don't")
// and unbalanced quotes do not swallow following tokens.
func extractPromptPathCandidates(text string) []string {
	var rawTokens []string
	var cur strings.Builder
	hasToken := false

	flush := func() {
		if !hasToken {
			return
		}
		if s := cur.String(); s != "" {
			rawTokens = append(rawTokens, s)
		}
		cur.Reset()
		hasToken = false
	}

	for i := 0; i < len(text); {
		r, size := utf8.DecodeRuneInString(text[i:])
		if unicode.IsSpace(r) {
			flush()
			i += size
			continue
		}
		if !hasToken && text[i] == '\'' {
			if tok, next, ok := readShellSingleQuoted(text, i); ok {
				if tok != "" {
					rawTokens = append(rawTokens, tok)
				}
				i = next
				continue
			}
		}
		if !hasToken && text[i] == '"' {
			if tok, next, ok := readDoubleQuoted(text, i); ok {
				if tok != "" {
					rawTokens = append(rawTokens, tok)
				}
				i = next
				continue
			}
		}
		hasToken = true
		cur.WriteString(text[i : i+size])
		i += size
	}
	flush()

	var candidates []string
	for _, tok := range rawTokens {
		cleaned := strings.Trim(tok, "()[]<>,;`")
		if cleaned == "" {
			continue
		}
		if looksLikePromptFilePath(cleaned) {
			candidates = append(candidates, cleaned)
		}
	}
	return candidates
}

// readShellSingleQuoted reads a single-quoted shell token starting at text[start]=='\”,
// supporting adjacent '\” single-quote escapes produced by shellQuote.
// Returns ok=false if the quote is not properly closed before end-of-string.
func readShellSingleQuoted(text string, start int) (string, int, bool) {
	var b strings.Builder
	i := start
	for i < len(text) {
		if text[i] == '\'' {
			i++
			closed := false
			for i < len(text) {
				if text[i] == '\'' {
					i++
					closed = true
					break
				}
				b.WriteByte(text[i])
				i++
			}
			if !closed {
				return "", start, false
			}
			// Continue concatenating shell-escaped '\'' segments directly attached to this token.
			if i+1 < len(text) && text[i] == '\\' && text[i+1] == '\'' {
				b.WriteByte('\'')
				i += 2
				continue
			}
			if i < len(text) && text[i] == '\'' {
				continue
			}
			if i == len(text) {
				return b.String(), i, true
			}
			r, _ := utf8.DecodeRuneInString(text[i:])
			if unicode.IsSpace(r) {
				return b.String(), i, true
			}
			// Trailing punctuation directly after closing quote (e.g. 'foo.png',).
			if strings.ContainsRune("()[]<>,;", r) {
				return b.String(), i, true
			}
			return "", start, false
		}
		return "", start, false
	}
	return b.String(), i, true
}

func readDoubleQuoted(text string, start int) (string, int, bool) {
	var b strings.Builder
	i := start + 1
	for i < len(text) {
		if text[i] == '\\' && i+1 < len(text) && (text[i+1] == '"' || text[i+1] == '\\') {
			b.WriteByte(text[i+1])
			i += 2
			continue
		}
		if text[i] == '"' {
			i++
			if i == len(text) {
				return b.String(), i, true
			}
			r, _ := utf8.DecodeRuneInString(text[i:])
			if unicode.IsSpace(r) || strings.ContainsRune("()[]<>,;", r) {
				return b.String(), i, true
			}
			return "", start, false
		}
		b.WriteByte(text[i])
		i++
	}
	return "", start, false
}

func looksLikePromptFilePath(s string) bool {
	if s == "" || strings.HasPrefix(s, "-") {
		return false
	}
	lower := strings.ToLower(s)
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") ||
		strings.HasPrefix(lower, "mailto:") || strings.HasPrefix(lower, "data:") ||
		strings.HasPrefix(lower, "file://") {
		return false
	}
	if filepath.IsAbs(s) {
		return true
	}
	if strings.ContainsRune(s, '/') || (runtime.GOOS == "windows" && strings.ContainsRune(s, '\\')) {
		return true
	}
	// Bare filename in project root (e.g. "screenshot.png" or "README.md").
	ext := filepath.Ext(s)
	return len(ext) >= 2 && len(ext) <= 10 && !strings.HasPrefix(s, ".")
}

func isACPImageExt(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp":
		return true
	default:
		return false
	}
}

func detectACPImageMIME(raw []byte) string {
	if len(raw) == 0 {
		return ""
	}
	ct := http.DetectContentType(raw)
	switch ct {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
		return ct
	default:
		return ""
	}
}

func acpFileMIME(path string) string {
	ext := strings.ToLower(filepath.Ext(path))
	if ext == "" {
		return ""
	}
	if mt := mime.TypeByExtension(ext); mt != "" {
		if base, _, ok := strings.Cut(mt, ";"); ok {
			return strings.TrimSpace(base)
		}
		return mt
	}
	switch ext {
	case ".go", ".rs", ".ts", ".tsx", ".jsx", ".py", ".rb", ".sh", ".bash", ".zsh",
		".toml", ".yaml", ".yml", ".md", ".markdown", ".sql", ".proto", ".c", ".h", ".cpp", ".hpp", ".java", ".kt", ".swift":
		return "text/plain"
	default:
		return ""
	}
}

func isACPTextBytes(raw []byte) bool {
	if bytes.IndexByte(raw, 0) >= 0 {
		return false
	}
	return utf8.Valid(raw)
}

func acpFileURI(absPath string) string {
	slash := filepath.ToSlash(absPath)
	if !strings.HasPrefix(slash, "/") {
		slash = "/" + slash
	}
	return (&url.URL{Scheme: "file", Path: slash}).String()
}

// appendAssistantImage keeps an inline base64 image from an ACP assistant
// update as a local file and attaches it to the active assistant message.
func (b *Bridge) appendAssistantImage(msgID, mimeType, base64Data string) {
	if base64Data == "" || b.skipReplay() {
		return
	}
	if b.hydrating.Load() {
		b.flushOpenUserMessage()
	}
	path, err := agent.KeepImage(mimeType, base64Data)
	if err != nil || path == "" {
		return
	}
	var flushed *acp.Record
	b.mu.Lock()
	if msgID != "" && b.curMsgID != "" && msgID != b.curMsgID && (b.curText.Len() > 0 || len(b.curImages) > 0) {
		flushed = &acp.Record{
			Type:   "assistant",
			ID:     b.curMsgID,
			Text:   b.curText.String(),
			Images: slices.Clone(b.curImages),
		}
		b.curText.Reset()
		b.curImages = nil
		b.stepNum++
		b.curStep = "acp:" + itoaUint64(b.stepNum)
		b.curMsgID = msgID
	} else if msgID != "" && b.curMsgID == "" {
		b.curMsgID = msgID
	}
	if !slices.Contains(b.curImages, path) {
		b.curImages = append(b.curImages, path)
	}
	b.mu.Unlock()
	if flushed != nil {
		b.appendRecord(*flushed)
	}
}

func itoaUint64(v uint64) string {
	if v == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return string(buf[i:])
}
