package engine

import (
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/mac-lucky/hassio-addons/onepassword_secrets/internal/ha"
	"github.com/mac-lucky/hassio-addons/onepassword_secrets/internal/refscan"
	"github.com/mac-lucky/hassio-addons/onepassword_secrets/internal/state"
)

// Notification IDs this add-on owns.
const (
	notifyError   = "onepassword_secrets_error"
	notifyRestart = "onepassword_secrets_restart"
	notifyDevices = "onepassword_secrets_devices"
	notifyToken   = "onepassword_secrets_token"
)

// RolledBackError reports a change that was written, failed to apply,
// and was rolled back.
type RolledBackError struct{ Reason string }

func (e *RolledBackError) Error() string { return "change rolled back: " + e.Reason }

// CoreDownError reports a written change Home Assistant gave no
// configuration check verdict on: it stays pending and is retried.
type CoreDownError struct{ Reason string }

func (e *CoreDownError) Error() string {
	return "Home Assistant did not answer the configuration check (" + e.Reason + ")"
}

// EventChanged is fired after a change is applied.
const EventChanged = "onepassword_secrets_changed"

// consumers is who has to act on a set of changed keys.
type consumers struct {
	// domains maps an integration to the changed keys its YAML uses.
	domains map[string][]string
	// addons maps a slug to the changed keys it uses.
	addons map[string][]string
	// devices are files outside Home Assistant's config (ESPHome device
	// YAML) that need a rebuild to pick a value up.
	devices map[string][]string
	// others are files no add-on or integration could be matched to.
	others map[string][]string
}

// consumersOf finds who uses the changed keys, per file: a reference is
// refreshed only when the key changed in the file it reads.
func (e *Engine) consumersOf(c *cycle, changed map[string][]string) consumers {
	targets := e.cfg.Options.SecretsFiles
	inFile := map[string]map[string]bool{}
	for f, keys := range changed {
		inFile[f] = map[string]bool{}
		for _, k := range keys {
			inFile[f][k] = true
		}
	}
	out := consumers{domains: map[string][]string{}, addons: map[string][]string{}, devices: map[string][]string{}, others: map[string][]string{}}
	add := func(m map[string][]string, k, key string) {
		if slices.Contains(m[k], key) {
			return
		}
		m[k] = append(m[k], key)
	}
	for _, r := range c.routed {
		target, _ := refscan.TargetFor(r, targets)
		if !inFile[target][r.Key] {
			continue
		}
		if r.Domain != "" {
			add(out.domains, r.Domain, r.Key)
			continue
		}
		top := strings.SplitN(r.File, "/", 2)[0]
		switch {
		case top == "esphome":
			add(out.devices, r.File, r.Key)
		case e.addonForDir(top) != "":
			add(out.addons, e.addonForDir(top), r.Key)
		default:
			add(out.others, r.File, r.Key)
		}
	}
	for _, a := range c.addonRefs {
		// Supervisor and the GitOps agent read the root file only.
		if inFile[targets[0]][a.Key] {
			add(out.addons, a.Slug, a.Key)
		}
	}
	return out
}

// coreDomains are the integrations whose YAML uses one of changed's keys,
// read from the file it changed in, sorted (consumersOf's domains).
func (e *Engine) coreDomains(changed map[string][]string) []string {
	targets := e.cfg.Options.SecretsFiles
	set := map[string]bool{}
	for _, r := range e.scan.Refs {
		if r.Domain == "" {
			continue
		}
		if target, ok := refscan.TargetFor(r, targets); ok && slices.Contains(changed[target], r.Key) {
			set[r.Domain] = true
		}
	}
	return sortedKeys(set)
}

// refreshCovers reports whether refreshing changed reaches every
// integration that uses a key in stale: each is reloaded, or Core is
// restarted (or a restart asked for), by the change's own refresh.
func (e *Engine) refreshCovers(changed, stale map[string][]string) bool {
	reached := map[string]bool{}
	for _, d := range e.coreDomains(changed) {
		reached[d] = true
	}
	for _, d := range e.coreDomains(stale) {
		if !reached[d] {
			return false
		}
	}
	return true
}

// addonForDir maps a top-level config directory to the add-on that reads
// it: "zigbee2mqtt" -> "45df7312_zigbee2mqtt". Exact slug or "<repo>_dir".
func (e *Engine) addonForDir(dir string) string {
	for _, a := range e.addons {
		if a.Slug == dir || strings.HasSuffix(a.Slug, "_"+dir) {
			return a.Slug
		}
	}
	return ""
}

func (e *Engine) addonName(slug string) string {
	for _, a := range e.addons {
		if a.Slug == slug {
			return a.Name
		}
	}
	return slug
}

func (e *Engine) addonRunning(slug string) bool {
	for _, a := range e.addons {
		if a.Slug == slug {
			return a.State == "started"
		}
	}
	return false
}

// safeErr renders an error from Home Assistant or Supervisor for the log,
// the panel and notifications: an HTTP error is its status code only,
// because Core's error text can quote configuration with secrets resolved.
func safeErr(err error) string {
	var se *ha.StatusError
	if errors.As(err, &se) {
		return fmt.Sprintf("%s returned HTTP %d", se.Path, se.Code)
	}
	return err.Error()
}

// safeReason keeps a check_config failure to its locations (ha's client
// already does; this holds for any HA implementation the engine gets).
func safeReason(reason string) string {
	if strings.HasPrefix(reason, "check_config ") {
		return reason
	}
	return ha.SafeCheckReason(reason)
}

// resumePending finishes a change a restart interrupted, or one waiting for
// Core to answer its configuration check.
func (e *Engine) resumePending(ctx context.Context, c *cycle) error {
	p := e.st.Pending
	if p == nil {
		return nil
	}
	if p.WaitingSince.IsZero() {
		e.record(state.KindInfo, "Finishing an interrupted change", "", p.Keys())
	} else if e.changeSignature(c) != "" {
		// Newer values came while Core did not answer: put the files back
		// as they were and let write() apply everything as one change, so
		// Core starts on the newest values and is refreshed once. If Core
		// was seen down, the rollback keeps that in CoreStale.
		e.rollback(p.Written, p.Before)
		c.jobs, c.routed = nil, nil
		e.plan(c)
		return nil
	}
	return e.refresh(ctx, c, p)
}

// refresh makes every consumer of the changed keys pick the new values up.
// Order: validate, reload what can reload, restart Core if needed (guarded,
// rolled back on failure), then restart add-ons once Supervisor's secrets
// cache has expired, then tell the owner about devices. Each finished stage
// is saved, so a restart of this add-on resumes where it stopped.
func (e *Engine) refresh(ctx context.Context, c *cycle, p *state.PendingRefresh) error {
	changed := p.Keys()
	who := e.consumersOf(c, p.Changed)
	var reloaded, restartedAddons []string
	coreRestarted := false

	if p.Stage != "addons" {
		var restartFor []string
		if len(who.domains) > 0 {
			domains := make([]string, 0, len(who.domains))
			for d := range who.domains {
				domains = append(domains, d)
			}
			sort.Strings(domains)
			if err := e.check(ctx, p, domains); err != nil {
				return err
			}
			services, err := e.ha.Services(ctx)
			if err != nil {
				services = nil
			}
			for _, d := range domains {
				service := reloadService(d)
				if services == nil || !services[d][service] {
					restartFor = append(restartFor, d)
					continue
				}
				e.setPhase("Reloading " + d)
				if err := e.ha.CallService(ctx, d, service, nil); err != nil {
					e.record(state.KindError, "Reloading "+d+" failed; it needs a restart", safeErr(err), who.domains[d])
					restartFor = append(restartFor, d)
					continue
				}
				reloaded = append(reloaded, d)
			}
			if len(reloaded) > 0 {
				e.record(state.KindRefresh, "Reloaded "+strings.Join(reloaded, ", "), "", changed)
			}
		}
		if len(restartFor) > 0 {
			if e.cfg.Options.CoreRestart == "auto" {
				if err := e.guardedRestart(ctx, p, restartFor, reloaded); err != nil {
					return err
				}
				coreRestarted = true
			} else {
				msg := "New secret values are written, but " + strings.Join(restartFor, ", ") + " only reads them at startup."
				need := restartFor
				if len(e.st.CoreStale) > 0 {
					// The restart asked for here also drops values Core may
					// still use from a change replaced while it was down, so
					// the mark goes into this request (saved by addPending).
					var also []string
					for _, d := range e.coreDomains(e.st.CoreStale) {
						if _, ok := who.domains[d]; !ok {
							also = append(also, d)
						}
					}
					if len(also) > 0 {
						need = dedupe(append(append([]string(nil), restartFor...), also...))
						msg += " Home Assistant may also have started with secret values that were replaced while it was not answering, so " + strings.Join(also, ", ") + " may still use them."
					}
					e.st.CoreStale = nil
					// The sensor Core lost while it was down must not count as
					// the restart asked for here (noticeOutsideRestart).
					e.lastPublished, e.publishedAt = "", time.Time{}
				}
				e.addPending(need)
				e.record(state.KindRestart, "Home Assistant needs a restart", "for "+strings.Join(need, ", "), changed)
				e.notify(ctx, notifyRestart, "1Password Secrets: restart needed", msg+" Restart Home Assistant to apply them.")
			}
		}
		p.Stage = "addons"
		e.st.Pending = p
		if err := e.st.Save(e.cfg.StatePath); err != nil {
			e.record(state.KindError, "Saving state failed", err.Error(), nil)
		}
	}

	if len(who.addons) > 0 && e.cfg.Options.RestartAddons {
		if wait := e.cfg.SupervisorSecretsDelay - e.cfg.Now().Sub(p.At); wait > 0 {
			e.setPhase("Waiting for Supervisor to re-read secrets.yaml")
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(wait):
			}
		}
		slugs := make([]string, 0, len(who.addons))
		for s := range who.addons {
			slugs = append(slugs, s)
		}
		sort.Strings(slugs)
		for _, slug := range slugs {
			if slug == e.cfg.SelfSlug {
				continue
			}
			if !e.addonRunning(slug) {
				e.record(state.KindInfo, e.addonName(slug)+" is not running; it reads the new value when it starts", "", who.addons[slug])
				continue
			}
			e.setPhase("Restarting " + e.addonName(slug))
			if err := e.ha.RestartAddon(ctx, slug); err != nil {
				e.record(state.KindError, "Restarting "+e.addonName(slug)+" failed", safeErr(err), who.addons[slug])
				continue
			}
			restartedAddons = append(restartedAddons, slug)
			e.record(state.KindRefresh, "Restarted "+e.addonName(slug), "", who.addons[slug])
		}
	} else if len(who.addons) > 0 {
		var names []string
		for s := range who.addons {
			names = append(names, e.addonName(s))
		}
		sort.Strings(names)
		e.record(state.KindRestart, "Add-ons need a restart: "+strings.Join(names, ", "), "restart_addons is off", changed)
	}

	if len(who.devices) > 0 {
		files := make([]string, 0, len(who.devices))
		for f := range who.devices {
			files = append(files, path.Base(f))
		}
		sort.Strings(files)
		e.record(state.KindRestart, "ESPHome devices need a new build", strings.Join(files, ", "), changed)
		e.notify(ctx, notifyDevices, "1Password Secrets: rebuild ESPHome devices",
			"These ESPHome devices use a secret that changed. Install them again from the ESPHome dashboard so they get the new value: "+strings.Join(files, ", ")+".")
	}
	for f, keys := range who.others {
		e.record(state.KindInfo, f+" uses a changed key", "Nothing known reads this file; restart whatever does.", keys)
	}

	e.dropPrevious(p.Written)
	e.st.Pending = nil
	if err := e.st.Save(e.cfg.StatePath); err != nil {
		e.record(state.KindError, "Saving state failed", err.Error(), nil)
	}
	e.setPhase("")
	files := make([]string, 0, len(p.Written))
	for _, w := range p.Written {
		files = append(files, w.Path)
	}
	e.fire(ctx, changed, files, reloaded, restartedAddons, coreRestarted)
	return nil
}

// check runs check_config on a written change; domains use its keys. Only
// an answer other than "valid" rolls it back and holds it. With no answer
// (Core starting, restarting or updating) the files and st.Pending stay as
// they are: Core reads the new values when it starts, and resumePending
// checks and applies the change on a later cycle (waitForCore bounds that).
func (e *Engine) check(ctx context.Context, p *state.PendingRefresh, domains []string) error {
	e.setPhase("Validating the configuration")
	ok, reason, err := e.ha.CheckConfig(ctx)
	if err != nil {
		return e.waitForCore(ctx, p, domains, err)
	}
	if !ok {
		reason = safeReason(reason)
		return e.fail2(ctx, p, domains, "the configuration check failed: "+reason,
			"Home Assistant's configuration check failed with the new values, so the secrets files were restored.\n\n"+reason)
	}
	p.WaitingSince = time.Time{}
	return nil
}

// coreDownTimeout is how long a written change waits for Core to answer its
// configuration check: as long as a guarded restart waits for Core.
const coreDownTimeout = 10 * time.Minute

// waitForCore keeps a change Core did not answer the check for pending,
// with its files, and notes whether Core's API root answers (CoreSeenDown).
// Past coreDownTimeout the change itself may be what keeps Core from
// answering (an http: value), so the previous files are restored and the
// change is held until Core answers again; if Core answers and only its
// check does not, that counts as a failed check.
func (e *Engine) waitForCore(ctx context.Context, p *state.PendingRefresh, domains []string, err error) error {
	e.setPhase("")
	if ctx.Err() != nil {
		// This add-on is stopping: the change stays pending as it is, and a
		// dead probe says nothing about Core.
		return ctx.Err()
	}
	up := e.ha.Probe(ctx)
	if p.WaitingSince.IsZero() || (!up && !p.CoreSeenDown) {
		if p.WaitingSince.IsZero() {
			p.WaitingSince = e.cfg.Now()
		}
		p.CoreSeenDown = p.CoreSeenDown || !up
		e.st.Pending = p
		if err := e.st.Save(e.cfg.StatePath); err != nil {
			e.record(state.KindError, "Saving state failed", err.Error(), nil)
		}
	}
	if e.cfg.Now().Sub(p.WaitingSince) < coreDownTimeout {
		return &CoreDownError{Reason: safeErr(err)}
	}
	why := fmt.Sprintf("Home Assistant did not answer the configuration check for %d minutes", int(coreDownTimeout/time.Minute))
	if up {
		return e.fail2(ctx, p, domains, why, why+", so the secrets files were restored.")
	}
	e.rollback(p.Written, p.Before)
	e.holdBack(p.Signature, why, true)
	e.record(state.KindError, "Rolled back: "+why, "The change is tried again once Home Assistant answers.", p.Keys())
	return &RolledBackError{Reason: why}
}

// fail2 rolls a change back, holds it, and says so. Core may have started
// on the files of a change it was seen down for, so it is then made to read
// the restored ones; a Core that answered throughout never loaded them.
func (e *Engine) fail2(ctx context.Context, p *state.PendingRefresh, domains []string, reason, message string) error {
	seenDown := p.CoreSeenDown
	e.rollback(p.Written, p.Before)
	e.holdBack(p.Signature, reason, false)
	e.record(state.KindError, "Rolled back: "+reason, "", p.Keys())
	if seenDown {
		message += "\n\n" + e.restartOntoRestored(ctx, p.Keys(), domains)
	}
	e.notify(ctx, notifyError, "1Password Secrets: change rolled back", message)
	e.setPhase("")
	return &RolledBackError{Reason: reason}
}

// restartOntoRestored restarts Core after a rollback, or with core_restart
// notify asks for the restart, so it drops the rejected values it may have
// started with while it did not answer. That also settles CoreStale, which
// the rollback set. Returns what it did, for the notification.
func (e *Engine) restartOntoRestored(ctx context.Context, keys, domains []string) string {
	const may = "Home Assistant may have started with the rejected values while it was not answering"
	if e.cfg.Options.CoreRestart != "auto" {
		domains = dedupe(append(append([]string(nil), domains...), e.coreDomains(e.st.CoreStale)...))
		e.st.CoreStale = nil
		e.addPending(domains)
		// The sensor Core lost in that restart must not count as the
		// restart asked for here (noticeOutsideRestart).
		e.lastPublished, e.publishedAt = "", time.Time{}
		e.record(state.KindRestart, "Home Assistant needs a restart", "to drop the rejected values", keys)
		return may + ". Restart it to load the restored ones."
	}
	e.setPhase("Restarting Home Assistant")
	e.record(state.KindRestart, "Restarting Home Assistant", "to drop the rejected values", keys)
	if ok, wentDown, why := e.restartAndWait(ctx); !ok {
		if !wentDown && ctx.Err() == nil {
			// Tried once; the notification tells the owner it failed. A
			// stop of this add-on keeps the mark for the next start.
			e.clearCoreStale()
		}
		e.record(state.KindError, why, "", keys)
		return may + ", and restarting it failed (" + why + "); check Home Assistant's log."
	}
	e.clearPending()
	e.record(state.KindRefresh, "Home Assistant is back", "", keys)
	return may + ", so it was restarted with the restored ones."
}

// settleCoreStale acts on CoreStale when no change will: none is in
// flight, and this cycle writes none (the files already hold the newest
// values, or the newest are a change held back for a reason other than
// Core not answering). Core may still use values the files no longer hold,
// so once it answers it is restarted once; with core_restart notify, or
// when that restart does not happen, a restart is asked for instead.
func (e *Engine) settleCoreStale(ctx context.Context, c *cycle) {
	if len(e.st.CoreStale) == 0 || e.st.Pending != nil {
		return
	}
	if sig := e.changeSignature(c); sig != "" && (sig != e.st.HeldBack || e.st.HeldForCore) {
		// write() builds a change that takes the mark over, now or once
		// Core answers and its hold lifts.
		return
	}
	keys := dedupe(flatten(e.st.CoreStale))
	domains := e.coreDomains(e.st.CoreStale)
	if len(domains) == 0 {
		// No integration's YAML uses those keys any more.
		e.clearCoreStale()
		return
	}
	if ctx.Err() != nil || !e.ha.Probe(ctx) {
		return // once Core answers again
	}
	if e.cfg.Options.CoreRestart != "auto" {
		e.st.CoreStale = nil
		e.askForRestart(ctx, domains, keys, "")
		return
	}
	e.setPhase("Restarting Home Assistant")
	defer e.setPhase("")
	e.record(state.KindRestart, "Restarting Home Assistant", "it may still use values replaced while it was not answering", keys)
	ok, wentDown, why := e.restartAndWait(ctx)
	switch {
	case ok:
		e.clearPending()
		e.record(state.KindRefresh, "Home Assistant is back", "", keys)
	case wentDown:
		// It went down, so it starts on the files as they are now.
		e.record(state.KindError, why, "", keys)
	case ctx.Err() != nil:
		// This add-on is stopping: the mark stays for the next start.
	default:
		e.record(state.KindError, why, "", keys)
		e.st.CoreStale = nil
		e.askForRestart(ctx, domains, keys, why)
	}
}

// askForRestart asks the owner to restart Core, which may still use values
// replaced while it was not answering: domains go to RestartPending and
// the restart notification says why.
func (e *Engine) askForRestart(ctx context.Context, domains, keys []string, failed string) {
	e.addPending(domains)
	// The sensor Core lost while it was down must not count as the restart
	// asked for here (noticeOutsideRestart).
	e.lastPublished, e.publishedAt = "", time.Time{}
	e.record(state.KindRestart, "Home Assistant needs a restart", "it may still use values replaced while it was not answering", keys)
	msg := "Home Assistant may have started with secret values that were replaced while it was not answering, so " + strings.Join(domains, ", ") + " may still use them."
	if failed != "" {
		msg += " Restarting it failed (" + failed + ")."
	}
	e.notify(ctx, notifyRestart, "1Password Secrets: restart needed", msg+" Restart Home Assistant to load the current values.")
}

// clearCoreStale drops CoreStale once Core loaded the files as they are, or
// the mark was acted on.
func (e *Engine) clearCoreStale() {
	if len(e.st.CoreStale) == 0 {
		return
	}
	e.st.CoreStale = nil
	if err := e.st.Save(e.cfg.StatePath); err != nil {
		e.record(state.KindError, "Saving state failed", err.Error(), nil)
	}
}

func flatten(m map[string][]string) []string {
	var out []string
	for _, keys := range m {
		out = append(out, keys...)
	}
	return out
}

// reloadService is the service that makes domain re-read its YAML.
func reloadService(domain string) string {
	if domain == "homeassistant" {
		return "reload_core_config"
	}
	return "reload"
}

// guardedRestart restarts Core for a change refresh already checked, waits
// for it to go down and come back, and on failure restores the previous
// files. Core that went down is restarted again onto them; Core that never
// went down still runs on the previous values, so only the domains this
// change reloaded are reloaded again (unless Core was seen down while the
// change waited: then CoreStale restarts it once it answers). A stop of
// this add-on in the middle leaves the change pending, to be resumed on
// the next start.
func (e *Engine) guardedRestart(ctx context.Context, p *state.PendingRefresh, reasons, reloaded []string) error {
	keys := p.Keys()
	e.setPhase("Restarting Home Assistant")
	e.record(state.KindRestart, "Restarting Home Assistant", "for "+strings.Join(reasons, ", "), keys)
	ok, wentDown, why := e.restartAndWait(ctx)
	if ok {
		e.clearPending()
		e.record(state.KindRefresh, "Home Assistant is back", "", keys)
		return nil
	}
	if ctx.Err() != nil {
		e.setPhase("")
		return ctx.Err()
	}
	e.rollback(p.Written, p.Before)
	e.holdBack(p.Signature, why, false)
	var msg string
	switch {
	case wentDown:
		e.record(state.KindError, "Rolled back: "+why, "Restarting again with the previous values.", keys)
		recovered, again, why2 := e.restartAndWait(ctx)
		if !again && ctx.Err() == nil {
			// Core went down on the new values after any wait: this restart
			// is what moves it off them, and the notification says it failed.
			e.clearCoreStale()
		}
		msg = "Home Assistant did not come back after a restart with the new secret values (" + why + "), so the previous secrets files were restored and it was restarted again."
		if !recovered {
			msg += " That restart failed too (" + why2 + "); check Home Assistant's log."
		}
	case len(reloaded) > 0:
		e.record(state.KindError, "Rolled back: "+why, "Reloading "+strings.Join(reloaded, ", ")+" with the previous values.", keys)
		msg = "Home Assistant did not restart for the new secret values (" + why + "), so the previous secrets files were restored and " + strings.Join(reloaded, ", ") + " reloaded with them."
		var failed []string
		for _, d := range reloaded {
			if err := e.ha.CallService(ctx, d, reloadService(d), nil); err != nil {
				failed = append(failed, d)
			}
		}
		if len(failed) > 0 {
			msg += " Reloading " + strings.Join(failed, ", ") + " failed; restart Home Assistant to load the restored values."
		}
	case p.CoreSeenDown:
		// Core may have started on these or replaced values while it was
		// not answering: CoreStale, which the rollback set, restarts it
		// once it answers.
		e.record(state.KindError, "Rolled back: "+why, "", keys)
		msg = "Home Assistant did not restart for the new secret values (" + why + "), so the previous secrets files were restored."
	default:
		e.record(state.KindError, "Rolled back: "+why, "Home Assistant kept running on the previous values.", keys)
		msg = "Home Assistant did not restart for the new secret values (" + why + "), so the previous secrets files were restored. It kept running on the previous values."
	}
	e.notify(ctx, notifyError, "1Password Secrets: restart failed, rolled back", msg)
	e.setPhase("")
	return &RolledBackError{Reason: why}
}

// restartAndWait restarts Core and reports whether it really went down and
// answered again, and whether it was seen down at all. A restart Supervisor
// or Core refused (an HTTP error) is a failure; a dropped connection is
// not, as long as Core is seen down. A cancelled ctx reports "interrupted".
// Core seen down starts on the files as they are, which settles CoreStale.
func (e *Engine) restartAndWait(ctx context.Context) (ok, wentDown bool, why string) {
	const interrupted = "interrupted"
	if err := e.ha.RestartCore(ctx); err != nil {
		if ctx.Err() != nil {
			return false, false, interrupted
		}
		var se *ha.StatusError
		if errors.As(err, &se) {
			return false, false, "Home Assistant refused the restart (" + safeErr(err) + ")"
		}
	}
	deadline := e.cfg.Now().Add(e.cfg.RestartDownTimeout)
	for e.cfg.Now().Before(deadline) {
		if !e.ha.Probe(ctx) {
			if ctx.Err() != nil {
				return false, false, interrupted
			}
			wentDown = true
			break
		}
		select {
		case <-ctx.Done():
			return false, false, interrupted
		case <-time.After(2 * time.Second):
		}
	}
	if !wentDown {
		return false, false, "Home Assistant did not restart"
	}
	e.clearCoreStale()
	if !e.ha.WaitHealthy(ctx, e.cfg.RestartUpTimeout) {
		if ctx.Err() != nil {
			return false, true, interrupted
		}
		return false, true, "Home Assistant did not come back in time"
	}
	return true, true, ""
}

// RestartCoreNow is the UI's "Restart Home Assistant" for a pending
// restart in notify mode. Guarded the same way, without a rollback (the
// files were written cycles ago).
func (e *Engine) RestartCoreNow(ctx context.Context) error {
	e.runMu.Lock()
	defer e.runMu.Unlock()
	e.setSyncing(true)
	defer e.setSyncing(false)
	e.setPhase("Validating the configuration")
	defer e.setPhase("")
	if ok, reason, err := e.ha.CheckConfig(ctx); err != nil || !ok {
		reason = safeReason(reason)
		if err != nil {
			reason = safeErr(err)
		}
		e.record(state.KindError, "Restart refused: the configuration check failed", reason, nil)
		return fmt.Errorf("configuration check failed: %s", reason)
	}
	e.setPhase("Restarting Home Assistant")
	e.record(state.KindRestart, "Restarting Home Assistant", "requested from the panel", nil)
	if ok, _, why := e.restartAndWait(ctx); !ok {
		e.record(state.KindError, why, "", nil)
		return errors.New(why)
	}
	e.clearPending()
	_ = e.ha.Dismiss(ctx, notifyRestart)
	e.record(state.KindRefresh, "Home Assistant is back", "", nil)
	return nil
}

// holdBack remembers a failed change so it is not retried every poll;
// untilCore lifts the hold once Core answers again.
func (e *Engine) holdBack(signature, reason string, untilCore bool) {
	e.st.HeldBack = signature
	e.st.HeldBackReason = reason
	e.st.HeldForCore = untilCore
	if err := e.st.Save(e.cfg.StatePath); err != nil {
		e.record(state.KindError, "Saving state failed", err.Error(), nil)
	}
}

func (e *Engine) addPending(domains []string) {
	set := map[string]bool{}
	for _, d := range e.st.RestartPending {
		set[d] = true
	}
	for _, d := range domains {
		set[d] = true
	}
	e.st.RestartPending = sortedKeys(set)
	_ = e.st.Save(e.cfg.StatePath)
}

func (e *Engine) clearPending() {
	if len(e.st.RestartPending) == 0 {
		return
	}
	e.st.RestartPending = nil
	_ = e.st.Save(e.cfg.StatePath)
}

func (e *Engine) setPhase(phase string) {
	e.mu.Lock()
	e.status.Phase = phase
	e.mu.Unlock()
}

func (e *Engine) notify(ctx context.Context, id, title, message string) {
	if err := e.ha.Notify(ctx, id, title, message); err != nil {
		e.record(state.KindError, "Could not create a notification", err.Error(), nil)
	}
}

// fire sends the change event. Keys and actions only, never a value.
func (e *Engine) fire(ctx context.Context, keys, files, reloaded, addons []string, core bool) {
	data := map[string]any{
		"keys":             keys,
		"files":            files,
		"reloaded":         nonNil(reloaded),
		"restarted_addons": nonNil(addons),
		"core_restarted":   core,
	}
	_ = e.ha.FireEvent(ctx, EventChanged, data)
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// routedRefs is exported for the status builder: who uses a key.
func usesOf(routed []refscan.Ref, addonRefs []refscan.AddonRef, key string) []Use {
	var out []Use
	for _, r := range routed {
		if r.Key != key {
			continue
		}
		u := Use{File: r.File, Line: r.Line, Domain: r.Domain}
		top := strings.SplitN(r.File, "/", 2)[0]
		switch {
		case r.Domain != "":
			u.Kind = "ha"
			u.Label = r.Domain
		case top == "esphome":
			u.Kind = "esphome"
			u.Label = strings.TrimSuffix(path.Base(r.File), path.Ext(r.File))
		default:
			u.Kind = "file"
			u.Label = top
		}
		out = append(out, u)
	}
	for _, a := range addonRefs {
		if a.Key == key {
			out = append(out, Use{Kind: "addon", Label: a.Name, File: a.Option})
		}
	}
	return out
}
