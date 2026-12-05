package forge

import (
	"cmp"
	"strings"
	"time"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// release is a repository release as GitHub, Forgejo, and Gitea REST APIs return it.
type release struct {
	ID              int64          `json:"id"`
	TagName         string         `json:"tag_name"`
	TargetCommitish string         `json:"target_commitish"`
	Name            string         `json:"name"`
	Body            string         `json:"body"`
	Draft           bool           `json:"draft"`
	Prerelease      bool           `json:"prerelease"`
	CreatedAt       time.Time      `json:"created_at"`
	PublishedAt     time.Time      `json:"published_at"`
	HTMLURL         string         `json:"html_url"`
	Author          releaseAuthor  `json:"author"`
	Assets          []releaseAsset `json:"assets"`
}

type releaseAuthor struct {
	Login    string `json:"login"`
	Username string `json:"username"`
}

type releaseAsset struct {
	Name               string `json:"name"`
	Size               int64  `json:"size"`
	DownloadCount      int64  `json:"download_count"`
	BrowserDownloadURL string `json:"browser_download_url"`
	ContentType        string `json:"content_type"`
}

func (r release) state() string {
	switch {
	case r.Draft:
		return "draft"
	case r.Prerelease:
		return "prerelease"
	default:
		return "published"
	}
}

func (r release) proto(latest bool) *protocol.ForgeItem {
	when := r.PublishedAt
	if when.IsZero() {
		when = r.CreatedAt
	}
	return &protocol.ForgeItem{
		Kind:       protocol.ForgeRelease,
		Number:     r.ID,
		Title:      cmp.Or(strings.TrimSpace(r.Name), r.TagName),
		Author:     cmp.Or(r.Author.Login, r.Author.Username),
		State:      r.state(),
		Url:        r.HTMLURL,
		Updated:    protocol.Time(when),
		Draft:      r.Draft,
		Head:       r.TargetCommitish,
		Tag:        r.TagName,
		Prerelease: r.Prerelease,
		Latest:     latest,
		Assets:     int32(len(r.Assets)),
	}
}

func (r release) detail(latest bool) *protocol.ForgeDetail {
	d := &protocol.ForgeDetail{
		Item: r.proto(latest),
		Body: r.Body,
	}
	for _, a := range r.Assets {
		d.Assets = append(d.Assets, &protocol.ForgeAsset{
			Name:        a.Name,
			Size:        a.Size,
			Downloads:   a.DownloadCount,
			Url:         a.BrowserDownloadURL,
			ContentType: a.ContentType,
		})
	}
	return d
}

// markLatestRelease marks the first published, non-prerelease release in a
// newest-first list as Latest, matching GitHub and Forgejo/Gitea semantics.
func markLatestRelease(items []*protocol.ForgeItem) {
	for _, it := range items {
		if !it.GetDraft() && !it.GetPrerelease() {
			it.Latest = true
			return
		}
	}
}
