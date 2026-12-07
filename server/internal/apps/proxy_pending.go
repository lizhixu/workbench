package apps

import (
	"fmt"
	"strings"
	"time"

	"watchman/server/internal/cert"
)

// Async domain binding: the missing certificates are issued in the background
// (cert.Hub.StartBindIssueTask) while the bind request itself has already
// been applied over plain HTTP, and this reconciler replays the whole request
// once every domain is covered. The HTTP handler returns immediately, so
// neither the create page nor the detail page has to sit on a multi-minute ACME
// poll — closing the browser no longer abandons the bind, and the site is
// reachable over HTTP in the meantime.
//
// Failure handling keeps failures visible without letting them pile up: the
// background issuance goes through cert.Hub.StartBindIssueTask, which records
// the attempt as ONE certificate-center row keyed by the domain set. A failure
// therefore shows up in the certificate center (status failed + LastError +
// log), while retrying the same domains rewrites that same row instead of
// appending another「签发失败」record. The intent (one per app, overwritten by
// each attempt) keeps the reason too, and is cleared once the binding upgrades.
const (
	pendingBindScanInterval = 30 * time.Second
	// pendingBindStartGrace tolerates the short window between persisting the
	// intent and the issuance task becoming visible (and a very fast restart).
	pendingBindStartGrace = 2 * time.Minute
	// pendingBindTaskLostGrace bounds how long an intent waits for a task that
	// no longer exists (tasks.json keeps at most 30 terminal tasks, and a
	// server restart marks running tasks failed).
	pendingBindTaskLostGrace = 30 * time.Minute
)

// RunPendingLoop reconciles pending async binds until stop is closed (nil stop
// means process lifetime). It is started by the wiring layer once the proxy
// handler exists; tests that never call it simply leave intents untouched.
func (h *ProxyHandler) RunPendingLoop(stop <-chan struct{}) {
	h.reconcilePendingBinds()
	ticker := time.NewTicker(pendingBindScanInterval)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
		case <-h.pendingWake:
		}
		h.reconcilePendingBinds()
	}
}

// kickPending wakes the reconciler without blocking the caller.
func (h *ProxyHandler) kickPending() {
	select {
	case h.pendingWake <- struct{}{}:
	default:
	}
}

// startPendingBind records the full requested binding as the app's single
// pending intent and kicks off one detached issuance for the missing domains.
// The live binding already landed over HTTP by the time this runs; completion
// only upgrades it to :443.
func (h *ProxyHandler) startPendingBind(plan *proxyBindPlan, req proxyBindReq, missing []string, intent []DomainBinding, reqBase string) (*ProxyPending, *proxyBindError) {
	ch := cert.ChallengePreference(strings.TrimSpace(req.Challenge))
	if !ch.Valid() {
		return nil, &proxyBindError{status: 400, msg: fmt.Sprintf("未知的验证方式: %q", req.Challenge)}
	}
	if ch == cert.ChallengeDNS01Manual {
		return nil, &proxyBindError{status: 400, msg: "DNS-01 手动解析需要人工添加 TXT 记录，不能后台自动签发；请到证书中心手动签发后再绑定"}
	}

	mergeCertID := strings.TrimSpace(req.MergeCertID)
	if mergeCertID != "" && req.SeparateCerts {
		return nil, &proxyBindError{status: 400, msg: "merge_cert_id 与 separate_certs 不能同时指定"}
	}
	var targetCert *cert.Certificate
	if mergeCertID != "" {
		crt, ok := h.hub.Get(mergeCertID)
		if !ok {
			return nil, &proxyBindError{status: 400, msg: "指定的合并目标证书不存在"}
		}
		targetCert = crt
	}

	accountID := strings.TrimSpace(req.AccountID)
	if accountID != "" {
		if _, ok := h.hub.GetAccount(accountID); !ok {
			return nil, &proxyBindError{status: 400, msg: fmt.Sprintf("ACME 机构账户 %s 不存在", accountID)}
		}
	} else if targetCert != nil && targetCert.AccountID != "" {
		if _, ok := h.hub.GetAccount(targetCert.AccountID); ok {
			accountID = targetCert.AccountID
		}
	}
	if accountID == "" {
		acc, err := h.hub.GetDefaultAccount()
		if err != nil {
			return nil, &proxyBindError{status: 400, msg: err.Error()}
		}
		accountID = acc.ID
	}

	h.pendingMu.Lock()
	defer h.pendingMu.Unlock()

	// The intent is one per app: an identical in-flight request is idempotent
	// (return the running task instead of starting a second ACME order). Compare
	// against the request as submitted — plan.domains has been rewritten with
	// the resolved cert ids by applyProxyBind and would never match the stored
	// intent, which would start a duplicate order on every re-save.
	separateCerts := req.SeparateCerts && mergeCertID == "" && len(missing) > 1
	if cur := h.currentPending(plan.app.ID); cur != nil &&
		cur.Status == ProxyPendingIssuing &&
		samePendingBinding(cur, intent, plan.mode, plan.gatewayHostID, plan.upstreamOverride, plan.websocket, mergeCertID, separateCerts) {
		return cur, nil
	}

	pp := &ProxyPending{
		Domains:       pendingBindings(intent),
		Mode:          plan.mode,
		GatewayHostID: plan.gatewayHostID,
		Upstream:      plan.upstreamOverride,
		WebSocket:     plan.websocket,
		AccountID:     accountID,
		Challenge:     string(ch),
		MergeCertID:   mergeCertID,
		SeparateCerts: separateCerts,
		ServingHostID: plan.targetHost,
		Status:        ProxyPendingIssuing,
		CreatedAt:     time.Now(),
	}
	if err := h.store.UpdateApp(plan.app.ID, func(a *Application) error {
		a.ProxyPending = pp
		return nil
	}); err != nil {
		return nil, &proxyBindError{status: 500, msg: err.Error()}
	}

	var (
		task    *cert.IssueTask
		taskIDs []string
		err     error
	)
	if mergeCertID != "" {
		mergedDomains, dropped, mErr := h.mergeExpansionDomains(targetCert, missing)
		if mErr != nil {
			h.failPendingBind(plan.app.ID, pp.CreatedAt, mErr.msg)
			return nil, mErr
		}
		if len(dropped) > 0 && h.log != nil {
			// 解绑的域名不再进入续签/扩签：证书收缩后这些名称不再被覆盖，
			// 需要时重新绑定会触发新的签发。
			h.log.Info("扩签自动剔除已解绑域名，证书将不再覆盖这些名称", "app", plan.app.ID, "cert", mergeCertID, "dropped", strings.Join(dropped, ","))
		}
		fwd := h.pendingMultiForwardSpec(plan.targetHost, plan.domains, mergedDomains, ch, reqBase)
		task, _, err = h.hub.StartReissueTaskWithForward(mergeCertID, mergedDomains, accountID, ch, fwd)
	} else if separateCerts {
		for _, d := range missing {
			var t *cert.IssueTask
			t, err = h.hub.StartBindIssueTask([]string{d}, accountID, ch, h.pendingForwardSpec(plan.targetHost, []string{d}, ch, reqBase))
			if err != nil {
				break
			}
			taskIDs = append(taskIDs, t.ID)
		}
	} else {
		// 后台签发仍要在证书中心留下记录（失败必须可见），但证书 ID 由域名集合
		// 派生：同一批域名重试反复覆盖同一条记录，不会一次失败多一条。
		task, err = h.hub.StartBindIssueTask(missing, accountID, ch, h.pendingForwardSpec(plan.targetHost, missing, ch, reqBase))
	}
	if err != nil {
		msg := "证书签发任务启动失败：" + err.Error()
		if len(taskIDs) > 0 {
			// 已启动的任务不会因为这次失败被取消，它们签出的证书仍会落在
			// 证书中心，失败文案必须说清楚，否则运维会以为全部没签。
			msg += fmt.Sprintf("（另有 %d 个域名的签发任务已启动，仍可能成功，请稍后查看证书中心）", len(taskIDs))
			h.updatePending(plan.app.ID, pp.CreatedAt, func(p *ProxyPending) {
				p.TaskID = taskIDs[0]
				p.TaskIDs = taskIDs
			})
		}
		h.failPendingBind(plan.app.ID, pp.CreatedAt, msg)
		return nil, &proxyBindError{status: 400, msg: msg}
	}
	h.updatePending(plan.app.ID, pp.CreatedAt, func(p *ProxyPending) {
		if len(taskIDs) > 0 {
			p.TaskID = taskIDs[0]
			p.TaskIDs = taskIDs
		} else if task != nil {
			p.TaskID = task.ID
		}
	})
	h.kickPending()

	return h.currentPending(plan.app.ID), nil
}

// pendingForwardSpec builds the serving-host http-01 forward for a background
// issuance. The domains are not bound yet, so the hub's binding-based
// resolution cannot find the host — the caller knows it from the request.
func (h *ProxyHandler) pendingForwardSpec(hostID string, domains []string, ch cert.ChallengePreference, reqBase string) *cert.HTTP01ForwardSpec {
	if ch != cert.ChallengeAuto && ch != cert.ChallengeHTTP01 {
		return nil
	}
	if hostID == "" {
		return nil
	}
	base := strings.TrimSpace(reqBase)
	if base == "" && h.panelBaseURL != nil {
		base = strings.TrimSpace(h.panelBaseURL())
	}
	if base == "" {
		return nil
	}
	return &cert.HTTP01ForwardSpec{Install: func() (func(), error) {
		return h.InstallHTTP01Forward(hostID, base, domains)
	}}
}

// pendingMultiForwardSpec builds a multi-host HTTP-01 forward spec when
// expanding an existing certificate whose SANs may span domains already bound
// on other serving hosts plus the new app domains on appHostID.
func (h *ProxyHandler) pendingMultiForwardSpec(appHostID string, appDomains []DomainBinding, mergedDomains []string, ch cert.ChallengePreference, reqBase string) *cert.HTTP01ForwardSpec {
	if ch != cert.ChallengeAuto && ch != cert.ChallengeHTTP01 {
		return nil
	}
	appSet := make(map[string]bool, len(appDomains))
	for _, b := range appDomains {
		if d := strings.ToLower(strings.TrimSpace(b.Domain)); d != "" && !strings.HasPrefix(d, "*.") {
			appSet[d] = true
		}
	}
	hostDomains := make(map[string][]string)
	var other []string
	for _, d := range mergedDomains {
		d = strings.ToLower(strings.TrimSpace(d))
		if d == "" || strings.HasPrefix(d, "*.") {
			continue
		}
		if appSet[d] && appHostID != "" {
			hostDomains[appHostID] = append(hostDomains[appHostID], d)
		} else {
			other = append(other, d)
		}
	}
	if len(other) > 0 {
		for hid, ds := range h.ServingHostsForDomains(other) {
			hostDomains[hid] = append(hostDomains[hid], ds...)
		}
	}
	if len(hostDomains) == 0 {
		return nil
	}
	base := strings.TrimSpace(reqBase)
	if base == "" && h.panelBaseURL != nil {
		base = strings.TrimSpace(h.panelBaseURL())
	}
	if base == "" {
		if panelHostID, _, ok := h.PanelHost(); ok && len(hostDomains) == 1 {
			if _, onlyPanel := hostDomains[panelHostID]; onlyPanel && h.primaryPort != nil {
				if port := strings.TrimSpace(h.primaryPort()); port != "" {
					base = "http://127.0.0.1:" + port
				}
			}
		}
	}
	if base == "" {
		return nil
	}
	return &cert.HTTP01ForwardSpec{Install: func() (func(), error) {
		return h.InstallHTTP01ForwardMulti(base, hostDomains)
	}}
}

func (h *ProxyHandler) currentPending(appID string) *ProxyPending {
	app, ok := h.store.GetApp(appID)
	if !ok || app.ProxyPending == nil {
		return nil
	}
	return app.ProxyPending
}

// updatePending applies fn only when the intent is still the one identified by
// createdAt — a retry replaces the intent, and a late callback from the
// previous attempt must not overwrite its state.
func (h *ProxyHandler) updatePending(appID string, createdAt time.Time, fn func(*ProxyPending)) {
	// A failed persist must not be silent: the TaskID write is what makes the
	// reconciler trust the intent (an empty TaskID times out after
	// pendingBindStartGrace and marks a still-running issuance failed).
	if err := h.store.UpdateApp(appID, func(a *Application) error {
		p := a.ProxyPending
		if p == nil || !p.CreatedAt.Equal(createdAt) {
			return nil
		}
		fn(p)
		p.UpdatedAt = time.Now()
		return nil
	}); err != nil {
		h.log.Warn("待生效绑定状态未能持久化", "app_id", appID, "error", err.Error())
	}
}

func (h *ProxyHandler) failPendingBind(appID string, createdAt time.Time, reason string) {
	h.updatePending(appID, createdAt, func(p *ProxyPending) {
		p.Status = ProxyPendingFailed
		p.Error = reason
	})
}

func (h *ProxyHandler) reconcilePendingBinds() {
	if h == nil || h.store == nil || h.hub == nil {
		return
	}
	for _, app := range h.store.ListApps() {
		if app.ProxyPending == nil {
			continue
		}
		h.reconcilePendingBind(app.ID)
	}
}

// reconcilePendingBind advances one intent: evaluate its issuance task, then
// apply the whole binding as soon as every domain is covered. Any failure is
// recorded on the intent (never on a certificate row) and left for a retry.
// The slow part (nginx ensure + push) runs without pendingMu so a user save
// is never blocked behind a background apply; the epoch check at the end
// keeps a retry that replaced the intent from being cleared by this apply.
func (h *ProxyHandler) reconcilePendingBind(appID string) {
	app, ok := h.store.GetApp(appID)
	if !ok || app.ProxyPending == nil {
		return
	}
	pp := app.ProxyPending

	switch pp.Status {
	case ProxyPendingFailed:
		// Waiting for a user-initiated retry (which replaces the intent).
		return
	case ProxyPendingIssuing:
		if reason, terminal := h.pendingTaskVerdict(pp); terminal {
			h.failPendingBind(appID, pp.CreatedAt, reason)
			return
		}
	default:
		// Unknown status from a hand-edited record: don't act on it.
		return
	}

	// Completion check runs whether or not the task is still running: a usable
	// certificate may already cover the set (e.g. issued right before a
	// restart, or by another flow), and the vhost must land as soon as it does.
	//
	// bindMu makes the whole validate → resolve → apply sequence atomic against
	// a user save: without it the intent could be replaced mid-apply and the
	// stale render would win (nginx and apps.json end up describing different
	// bindings). pendingMu is deliberately NOT held: a save must never wait for
	// a background nginx push before recording its intent.
	h.bindMu.Lock()
	defer h.bindMu.Unlock()
	plan, perr := h.planProxyBind(appID, pendingToBindReq(pp))
	if perr != nil {
		h.failPendingBind(appID, pp.CreatedAt, "待生效绑定校验失败："+perr.msg)
		return
	}
	pairs, missing, rerr := resolveProxyCertsWithPreferred(h.hub, plan.domains, pp.MergeCertID)
	if rerr != nil {
		h.failPendingBind(appID, pp.CreatedAt, "待生效绑定证书校验失败："+rerr.msg)
		return
	}
	if len(missing) > 0 {
		return
	}
	if cur := h.currentPending(appID); cur == nil || !cur.CreatedAt.Equal(pp.CreatedAt) {
		// Superseded while we resolved; the newer intent owns the binding.
		return
	}
	plan.pendingEpoch = pp.CreatedAt
	warnings, aerr := h.applyProxyBind(plan, pairs, proxyIssueWish{mergeCertID: pp.MergeCertID, separateCerts: pp.SeparateCerts})
	if aerr != nil {
		h.failPendingBind(appID, pp.CreatedAt, "证书已签发但反代落地失败："+aerr.msg)
		return
	}
	if len(warnings) > 0 {
		h.log.Warn("待生效绑定落地后有残留未清理", "app", app.Name, "warnings", strings.Join(warnings, "；"))
	}
	h.log.Info("后台签发完成，域名绑定已生效", "app", app.Name, "domains", domainNames(pp.Domains))
}

// pendingTaskVerdict decides whether the intent's issuance can no longer
// succeed on its own. terminal=false means "still running / not yet visible".
// A successful task returns terminal=false as well: the completion check that
// follows decides whether the certificate actually covers the requested set.
func (h *ProxyHandler) pendingTaskVerdict(pp *ProxyPending) (reason string, terminal bool) {
	ids := pp.allTaskIDs()
	if len(ids) == 0 {
		if time.Since(pp.CreatedAt) > pendingBindStartGrace {
			return "签发任务未启动（服务可能在受理后重启），请重试", true
		}
		return "", false
	}
	var (
		runningCount int
		missingCount int
		failedMsgs   []string
	)
	for _, tid := range ids {
		task, ok := h.hub.GetTask(tid)
		if !ok {
			missingCount++
			continue
		}
		switch task.Status {
		case cert.TaskFailed:
			msg := task.Error
			if msg == "" {
				msg = "证书签发失败"
			}
			if len(ids) > 1 && len(task.Domains) > 0 {
				msg = strings.Join(task.Domains, ",") + ": " + msg
			}
			failedMsgs = append(failedMsgs, msg)
		case cert.TaskSuccess:
		default:
			runningCount++
		}
	}
	if runningCount > 0 {
		return "", false
	}
	if len(failedMsgs) > 0 {
		return strings.Join(failedMsgs, "；"), true
	}
	if missingCount > 0 && time.Since(pp.CreatedAt) > pendingBindTaskLostGrace {
		return "签发任务已丢失（服务重启或任务记录过期），请重试", true
	}
	return "", false
}

func pendingToBindReq(pp *ProxyPending) proxyBindReq {
	req := proxyBindReq{
		Mode:          pp.Mode,
		GatewayHostID: pp.GatewayHostID,
		Upstream:      strings.TrimSpace(pp.Upstream),
		WebSocket:     pp.WebSocket,
	}
	for _, d := range pp.Domains {
		req.Domains = append(req.Domains, proxyDomainReq{
			Domain:     d.Domain,
			CertID:     d.CertID,
			HTTPS:      d.HTTPS,
			ForceHTTPS: d.ForceHTTPS,
		})
	}
	return req
}

func pendingBindings(domains []DomainBinding) []DomainBinding {
	out := make([]DomainBinding, len(domains))
	copy(out, domains)
	return out
}

// samePendingBinding reports whether pp describes the same binding request as
// the given (as-submitted) domain list + topology. Cert ids are compared as
// submitted: an empty id means "let the server resolve it", which is exactly
// the field an issuance changes, so auto-resolved ids must not count as a
// difference — but a switch between explicit and automatic does.
func samePendingBinding(pp *ProxyPending, domains []DomainBinding, mode, gatewayHostID, upstream string, ws *bool, mergeCertID string, separateCerts bool) bool {
	if pp == nil || pp.Mode != mode || pp.GatewayHostID != gatewayHostID || pp.MergeCertID != mergeCertID || pp.SeparateCerts != separateCerts {
		return false
	}
	if strings.TrimSpace(pp.Upstream) != strings.TrimSpace(upstream) || !boolPtrEqual(pp.WebSocket, ws) {
		return false
	}
	if len(pp.Domains) != len(domains) {
		return false
	}
	for _, d := range domains {
		found := false
		for _, p := range pp.Domains {
			if p.Domain != d.Domain || p.CertID != d.CertID ||
				!boolPtrEqual(p.HTTPS, d.HTTPS) || p.ForceHTTPS != d.ForceHTTPS {
				continue
			}
			found = true
			break
		}
		if !found {
			return false
		}
	}
	return true
}

// proxyIssueWish is what the current request asked the background issuance to
// do. keepPending compares it against the stored intent so a save that changes
// the merge target (or the split mode) supersedes the old pending instead of
// silently keeping an order the operator no longer wants.
type proxyIssueWish struct {
	mergeCertID   string
	separateCerts bool
}

// keepPending decides whether a completed apply must leave the app's pending
// intent alone:
//   - the apply is that intent's completion (pendingEpoch matched) → consume it;
//   - the request is the same intent as submitted (e.g. an operator without
//     issue rights re-saving the form while the admin's issuance runs) → keep
//     it, otherwise a routine save silently abandons an upgrade that is still
//     in flight and the issued certificate never reaches the vhost;
//   - anything else (domains/topology changed, HTTPS turned off, or a different
//     merge target / issuance split) supersedes the old intent, so it is dropped.
func keepPending(pp *ProxyPending, plan *proxyBindPlan, intent []DomainBinding, wish proxyIssueWish) bool {
	if pp == nil || plan == nil {
		return false
	}
	if !plan.pendingEpoch.IsZero() {
		return false
	}
	wishNote := wish
	if wishNote.mergeCertID == "" && !wishNote.separateCerts {
		// The request expressed no issuance intent at all (a routine save that
		// only touched the upstream, say). That is "no opinion", not "switch
		// to bundle": keep comparing against the stored intent.
		wishNote = proxyIssueWish{mergeCertID: pp.MergeCertID, separateCerts: pp.SeparateCerts}
	}
	return samePendingBinding(pp, intent, plan.mode, plan.gatewayHostID, plan.upstreamOverride, plan.websocket, wishNote.mergeCertID, wishNote.separateCerts)
}

// validatePendingIssue rejects auto-issue parameters that cannot work, before
// the binding is applied. A missing ACME account is not rejected here on
// purpose — that is a configuration gap, not a bad request, and the binding
// still lands over HTTP with an explanatory warning.
func (h *ProxyHandler) validatePendingIssue(req proxyBindReq) *proxyBindError {
	if strings.TrimSpace(req.MergeCertID) != "" && req.SeparateCerts {
		return &proxyBindError{status: 400, msg: "merge_cert_id 与 separate_certs 不能同时指定"}
	}
	ch := cert.ChallengePreference(strings.TrimSpace(req.Challenge))
	if !ch.Valid() {
		return &proxyBindError{status: 400, msg: fmt.Sprintf("未知的验证方式: %q", req.Challenge)}
	}
	if ch == cert.ChallengeDNS01Manual {
		return &proxyBindError{status: 400, msg: "DNS-01 手动解析需要人工添加 TXT 记录，不能后台自动签发；请到证书中心手动签发后再绑定"}
	}
	if id := strings.TrimSpace(req.AccountID); id != "" {
		if _, ok := h.hub.GetAccount(id); !ok {
			return &proxyBindError{status: 400, msg: fmt.Sprintf("ACME 机构账户 %s 不存在", id)}
		}
	}
	return nil
}

func boolPtrEqual(a, b *bool) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func domainNames(bindings []DomainBinding) string {
	out := make([]string, 0, len(bindings))
	for _, b := range bindings {
		if b.Domain != "" {
			out = append(out, b.Domain)
		}
	}
	return strings.Join(out, ", ")
}
