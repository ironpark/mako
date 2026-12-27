package gui

import (
	"os"
	"slices"
	"sync"

	"github.com/ironpark/ggui/ui"

	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/wire/config"
)

// persister writes the window's settings to disk off the UI goroutine:
// config.json, under its file lock and synced, and the theme files. A
// write can wait on the lock the daemon holds, or on a slow disk, and the
// window must not wait with it. Jobs run one at a time in the order asked
// for; what each hands back runs on the UI goroutine, in the same order,
// to take in what was written and tell of what failed.
type persister struct {
	// post is how to run a function on the UI goroutine, the model's,
	// which the window sets once it runs. Without one, before then or
	// where there is no window, jobs run at once on the caller: there is
	// no UI loop to keep responsive.
	post func() func(func())

	mu      sync.Mutex
	idle    sync.Cond
	jobs    []persistJob // waiting, in order
	running bool         // a goroutine runs jobs
	results []func()     // to run on the UI goroutine, in order
}

// persistJob is one write. run runs on the writer and returns what to run
// on the UI goroutine after, or nil. A job with a key replaces one waiting
// with the same key: a theme's colours dragged write the file once for the
// last of them, not for each.
type persistJob struct {
	key string
	run func() func()
}

func newPersister(post func() func(func())) *persister {
	p := &persister{post: post}
	p.idle.L = &p.mu
	return p
}

// do runs job's write on the writer, in order, replacing one waiting under
// the same key if key is not "".
func (p *persister) do(key string, run func() func()) {
	if p.post() == nil {
		if then := run(); then != nil {
			then()
		}
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	job := persistJob{key, run}
	if i := slices.IndexFunc(p.jobs, func(j persistJob) bool { return key != "" && j.key == key }); i >= 0 {
		p.jobs[i] = job
	} else {
		p.jobs = append(p.jobs, job)
	}
	if !p.running {
		p.running = true
		go p.loop()
	}
}

func (p *persister) loop() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for len(p.jobs) > 0 {
		job := p.jobs[0]
		p.jobs = slices.Delete(p.jobs, 0, 1)
		p.mu.Unlock()
		then := job.run()
		p.mu.Lock()
		if then != nil {
			p.results = append(p.results, then)
			if len(p.results) == 1 {
				// Posted unlocked: a post that runs it at once takes the lock.
				p.mu.Unlock()
				p.post()(p.takeResults)
				p.mu.Lock()
			}
		}
	}
	p.running = false
	p.idle.Broadcast()
}

// takeResults runs, on the UI goroutine, what the jobs done handed back.
func (p *persister) takeResults() {
	p.mu.Lock()
	results := p.results
	p.results = nil
	p.mu.Unlock()
	for _, then := range results {
		then()
	}
}

// wait returns once every write asked for has reached disk: before the
// window goes, so no setting changed is lost.
func (p *persister) wait() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for p.running {
		p.idle.Wait()
	}
}

// sync waits, on the UI goroutine, for every write asked for to reach disk,
// and takes in what they handed back, for what reads what was written.
func (p *persister) sync() {
	p.wait()
	p.takeResults()
}

// editConfig changes config.json with edit on the persister, then takes
// section, the one edit changes, into the window's configuration with take.
// Only that section is taken, not the whole file as saved: a save of the
// Settings form landing between this write and its taking in must not be
// rolled back. done follows on the UI goroutine and tells how the write went;
// nil has a notice tell. edit runs on the writer and must not touch the
// model.
func (m *model) editConfig(section string, edit func(*config.Document) (config.MergeReport, error), take func(dst, saved *config.Config), done func(config.EditResult, error)) {
	if done == nil {
		done = m.toastConfigEdit
	}
	// The writer reads its own copy: m.cfg is the UI goroutine's.
	base := m.cfg.Clone()
	m.persist.do("", func() func() {
		res, err := config.Edit(config.EditOptions{Fallback: base, Base: base}, edit)
		return func() {
			if err == nil && res.SectionErrors[section] == nil {
				take(m.cfg, res.Saved)
			}
			m.syncNonFormSignalsFromCfg(m.cfg) // or back from what was shown ahead of the write
			if res.Changed && m.link != nil {
				m.link.pollNow()
			}
			done(res, err)
		}
	})
}

// toastConfigEdit tells of a write of config.json that failed, or that met
// changes made there meanwhile.
func (m *model) toastConfigEdit(res config.EditResult, err error) {
	if err != nil {
		m.toast(ui.Toast(Tf("Could not save: %v", err), "").Destructive())
		return
	}
	m.notifyMergeReportToast(res.Report)
}

// takeWorkspaceSection and those below copy a section from a
// configuration as saved.
func takeWorkspaceSection(dst, saved *config.Config) { dst.Workspace = saved.Clone().Workspace }

func takeContextServers(dst, saved *config.Config) {
	dst.ContextServers = saved.Clone().ContextServers
}

func takeSSHHosts(dst, saved *config.Config) { dst.SSHHosts = saved.Clone().SSHHosts }

func takeProjectDirs(dst, saved *config.Config) {
	dst.ProjectDirs = slices.Clone(saved.ProjectDirs)
}

// writeTheme saves p as the theme name on the persister: of the colours
// changed while one write is under way, only the last is written.
func (m *model) writeTheme(name string, p skin.Palette) {
	m.persist.do("theme:"+name, func() func() {
		if err := saveTheme(name, p); err != nil {
			return func() { m.toast(ui.Toast(T("Could not save the theme"), err.Error()).Destructive()) }
		}
		return nil
	})
}

// deleteThemeFile removes the theme name's file on the persister, in place
// of a write of it still waiting, then calls done on the UI goroutine.
func (m *model) deleteThemeFile(name string, done func()) {
	m.persist.do("theme:"+name, func() func() {
		err := removeTheme(name)
		return func() {
			if err != nil && !os.IsNotExist(err) {
				m.toast(ui.Toast(T("Could not delete the theme"), err.Error()).Destructive())
				return
			}
			done()
		}
	})
}
