package api

import (
	"context"
	"log/slog"
	"net/http"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/liangbinchen2013/fast-oj/internal/attachfs"
	"github.com/liangbinchen2013/fast-oj/internal/casefs"
	"github.com/liangbinchen2013/fast-oj/internal/config"
	"github.com/liangbinchen2013/fast-oj/internal/store"
)

// hitCounters counts requests by method for the statistics page. They live in
// memory on purpose: persisting them would mean a write on every request, which is
// exactly the hot path this project keeps short. They therefore read "since this
// process started", and a restart resets them.
type hitCounters struct {
	get   atomic.Uint64
	post  atomic.Uint64
	other atomic.Uint64
}

func (h *hitCounters) note(method string) {
	switch method {
	case http.MethodGet:
		h.get.Add(1)
	case http.MethodPost:
		h.post.Add(1)
	default: // HEAD、OPTIONS 和任何别的动词，都不冒充成 GET
		h.other.Add(1)
	}
}

type Server struct {
	cfg     config.Config
	log     *slog.Logger
	db      *store.DB
	cases   *casefs.Store
	attach  *attachfs.Store
	cache   *siteCache
	hits    hitCounters
	bans    banCache
	traffic trafficTable
	// marks 与 limiter 是动态限流的两半（见 ratelimit.go）：名单里有什么，以及
	// 每个地址的四个窗口账本。
	marks   markCache
	limiter rateLimiter
	// markedRate / markedBurst 是标记地址的带宽口径（字节/秒、突发字节）。产品口径
	// 是 1 KB/s；测试把这两个数开大，免得每个限流用例都要真等十几秒。
	markedRate  float64
	markedBurst float64
	// disk 缓存整棵数据目录的统计：数一遍是磁盘上的活，状态页不该每次都付这笔钱。
	disk diskCache
	// muPublic guards the two IP-gate stamps: publicSeen throttles the once-a-minute
	// write that keeps the page unlocked across a restart, publicOn caches the lookup
	// so a loopback-only deployment does not query the database on every render.
	muPublic      sync.Mutex
	publicSeen    time.Time
	publicChecked time.Time
	publicOn      bool
	started       time.Time
}

func New(cfg config.Config, log *slog.Logger, db *store.DB) *Server {
	return &Server{
		cfg: cfg, log: log, db: db, cases: casefs.New(cfg.DataDir),
		attach: attachfs.New(cfg.DataDir),
		cache:  &siteCache{}, started: time.Now(),
		markedRate: defaultMarkedRate, markedBurst: defaultMarkedBurst,
	}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.handleHealthz)
	mux.HandleFunc("GET /about", s.handleAbout)
	// 不登录也要能读的两页，加上给搜索引擎的公开内容清单。
	mux.HandleFunc("GET /docs", s.handleSiteDocs)
	mux.HandleFunc("GET /updates", s.handleUpdates)
	mux.HandleFunc("GET /sitemap.xml", s.handleSitemap)

	mux.HandleFunc("GET /search", s.handleSearch)

	mux.HandleFunc("GET /problems", s.handleProblemList)
	mux.HandleFunc("GET /problems/new", s.handleProblemNew)
	mux.HandleFunc("POST /problems", s.handleProblemCreate)
	mux.HandleFunc("GET /problems/{key}", s.handleProblemGet)
	mux.HandleFunc("GET /problems/{key}/edit", s.handleProblemEdit)
	mux.HandleFunc("POST /problems/{key}", s.handleProblemUpdate)
	mux.HandleFunc("POST /problems/{key}/delete", s.handleProblemDelete)
	mux.HandleFunc("GET /problems/{key}/cases", s.handleCasesPage)
	mux.HandleFunc("POST /problems/{key}/cases", s.handleCaseCreate)
	mux.HandleFunc("POST /problems/{key}/cases/upload", s.handleCaseUpload)
	mux.HandleFunc("GET /problems/{key}/cases/download", s.handleCaseDownload)
	mux.HandleFunc("POST /problems/{key}/cases/batch", s.handleCasesBatch)
	mux.HandleFunc("POST /problems/{key}/cases/wipe", s.handleCaseWipe)
	mux.HandleFunc("POST /problems/{key}/judge_program", s.handleJudgeProgram)
	// 题目与工单附件：上传走各自页面，下载只有 /attachments/{id} 一个入口。
	mux.HandleFunc("POST /problems/{key}/attachments", s.handleProblemAttachmentUpload)
	mux.HandleFunc("POST /problems/{key}/attachments/{id}/delete", s.handleProblemAttachmentDelete)
	mux.HandleFunc("POST /tickets/{id}/attachments", s.handleTicketAttachmentUpload)
	mux.HandleFunc("POST /tickets/{id}/attachments/{attachment}/delete", s.handleTicketAttachmentDelete)
	mux.HandleFunc("GET /attachments/{id}", s.handleAttachmentGet)
	mux.HandleFunc("GET /problems/{key}/cases/{id}/edit", s.handleCaseEditPage)
	mux.HandleFunc("POST /problems/{key}/cases/{id}/edit", s.handleCaseSave)
	mux.HandleFunc("POST /problems/{key}/cases/{id}/delete", s.handleCaseDelete)
	mux.HandleFunc("GET /problems/{key}/cases/{name}/{which}", s.handleCaseBody)
	mux.HandleFunc("GET /problems/{key}/topics", s.handleProblemTopics)
	mux.HandleFunc("GET /problems/{key}/solutions", s.handleProblemSolutions)
	mux.HandleFunc("POST /problems/{key}/favorite", s.handleFavoriteToggle)
	mux.HandleFunc("GET /favorites", s.handleFavorites)
	mux.HandleFunc("GET /review", s.handleReview)

	// 题解与专栏共用一套处理器；kind 由路由固定，表单里没有可以伪造的字段。
	mux.HandleFunc("GET /solutions", func(w http.ResponseWriter, r *http.Request) {
		s.handleArticleList(w, r, store.ArticleSolution)
	})
	mux.HandleFunc("GET /solutions/new", func(w http.ResponseWriter, r *http.Request) {
		s.handleArticleNew(w, r, store.ArticleSolution)
	})
	mux.HandleFunc("POST /solutions", func(w http.ResponseWriter, r *http.Request) {
		s.handleArticleCreate(w, r, store.ArticleSolution)
	})
	mux.HandleFunc("GET /solutions/{id}", func(w http.ResponseWriter, r *http.Request) {
		s.handleArticleGet(w, r, store.ArticleSolution)
	})
	mux.HandleFunc("GET /solutions/{id}/edit", func(w http.ResponseWriter, r *http.Request) {
		s.handleArticleEdit(w, r, store.ArticleSolution)
	})
	mux.HandleFunc("POST /solutions/{id}", func(w http.ResponseWriter, r *http.Request) {
		s.handleArticleUpdate(w, r, store.ArticleSolution)
	})
	mux.HandleFunc("POST /solutions/{id}/delete", func(w http.ResponseWriter, r *http.Request) {
		s.handleArticleDelete(w, r, store.ArticleSolution)
	})
	mux.HandleFunc("GET /columns", func(w http.ResponseWriter, r *http.Request) {
		s.handleArticleList(w, r, store.ArticleColumn)
	})
	mux.HandleFunc("GET /columns/new", func(w http.ResponseWriter, r *http.Request) {
		s.handleArticleNew(w, r, store.ArticleColumn)
	})
	mux.HandleFunc("POST /columns", func(w http.ResponseWriter, r *http.Request) {
		s.handleArticleCreate(w, r, store.ArticleColumn)
	})
	mux.HandleFunc("GET /columns/{id}", func(w http.ResponseWriter, r *http.Request) {
		s.handleArticleGet(w, r, store.ArticleColumn)
	})
	mux.HandleFunc("GET /columns/{id}/edit", func(w http.ResponseWriter, r *http.Request) {
		s.handleArticleEdit(w, r, store.ArticleColumn)
	})
	mux.HandleFunc("POST /columns/{id}", func(w http.ResponseWriter, r *http.Request) {
		s.handleArticleUpdate(w, r, store.ArticleColumn)
	})
	mux.HandleFunc("POST /columns/{id}/delete", func(w http.ResponseWriter, r *http.Request) {
		s.handleArticleDelete(w, r, store.ArticleColumn)
	})

	// 题单：登录用户都能建，作者（或 problem.edit.any）维护其中的题。
	mux.HandleFunc("GET /objective", s.handleObjectiveList)
	mux.HandleFunc("GET /objective/new", s.handleObjectiveNew)
	mux.HandleFunc("POST /objective", s.handleObjectiveCreate)
	mux.HandleFunc("GET /objective/{id}", s.handleObjectiveGet)
	mux.HandleFunc("POST /objective/{id}", s.handleObjectiveUpdate)
	mux.HandleFunc("POST /objective/{id}/answer", s.handleObjectiveAnswer)
	mux.HandleFunc("GET /objective/{id}/edit", s.handleObjectiveEdit)
	mux.HandleFunc("POST /objective/{id}/delete", s.handleObjectiveDelete)

	mux.HandleFunc("GET /trainings", s.handleTrainingList)
	mux.HandleFunc("GET /trainings/new", s.handleTrainingNew)
	mux.HandleFunc("POST /trainings", s.handleTrainingCreate)
	mux.HandleFunc("GET /trainings/{id}", s.handleTrainingGet)
	mux.HandleFunc("GET /trainings/{id}/edit", s.handleTrainingEdit)
	mux.HandleFunc("POST /trainings/{id}", s.handleTrainingUpdate)
	mux.HandleFunc("POST /trainings/{id}/delete", s.handleTrainingDelete)
	mux.HandleFunc("POST /trainings/{id}/problems", s.handleTrainingProblemAdd)
	mux.HandleFunc("POST /trainings/{id}/problems/{problemKey}/remove", s.handleTrainingProblemRemove)

	// 团队：公开信息谁都能看，团队题库与成员管理按队内身份判定。
	mux.HandleFunc("GET /teams", s.handleTeamList)
	mux.HandleFunc("GET /teams/new", s.handleTeamNew)
	mux.HandleFunc("POST /teams", s.handleTeamCreate)
	mux.HandleFunc("GET /teams/{id}", s.handleTeamGet)
	mux.HandleFunc("GET /teams/{id}/edit", s.handleTeamEdit)
	mux.HandleFunc("POST /teams/{id}", s.handleTeamUpdate)
	mux.HandleFunc("POST /teams/{id}/delete", s.handleTeamDelete)
	mux.HandleFunc("POST /teams/{id}/join", s.handleTeamJoin)
	mux.HandleFunc("POST /teams/{id}/leave", s.handleTeamLeave)
	mux.HandleFunc("POST /teams/{id}/members/{handle}/remove", s.handleTeamMemberRemove)
	mux.HandleFunc("POST /teams/{id}/problems", s.handleTeamProblemAdd)
	mux.HandleFunc("POST /teams/{id}/problems/{problemKey}/remove", s.handleTeamProblemRemove)

	mux.HandleFunc("GET /topics", s.handleTopicList)
	mux.HandleFunc("GET /topics/new", s.handleTopicNew)
	mux.HandleFunc("POST /topics", s.handleTopicCreate)
	mux.HandleFunc("GET /topics/{id}", s.handleTopicGet)
	mux.HandleFunc("POST /topics/{id}/delete", s.handleTopicDelete)
	mux.HandleFunc("POST /topics/{id}/comment", s.handleTopicComment)
	mux.HandleFunc("POST /topics/{id}/vote", s.handlePollVote)

	// 群聊与剪贴板是社区扩展：群聊公开可读、登录才能发言；剪贴板只属于登录用户。
	mux.HandleFunc("GET /chat", s.handleChatList)
	mux.HandleFunc("POST /chat", s.handleChatCreate)
	mux.HandleFunc("GET /chat/{id}", s.handleChatGet)
	mux.HandleFunc("POST /chat/{id}", s.handleChatPost)
	mux.HandleFunc("POST /chat/{id}/delete", s.handleChatRoomDelete)
	mux.HandleFunc("POST /chat/messages/{id}/delete", s.handleChatMessageDelete)
	mux.HandleFunc("GET /clipboard", s.handleClipboardList)
	mux.HandleFunc("POST /clipboard", s.handleClipboardCreate)
	mux.HandleFunc("POST /clipboard/{id}", s.handleClipboardUpdate)
	mux.HandleFunc("POST /clipboard/{id}/delete", s.handleClipboardDelete)

	mux.HandleFunc("GET /tickets", s.handleTicketList)
	mux.HandleFunc("GET /tickets/new", s.handleTicketNew)
	mux.HandleFunc("POST /tickets", s.handleTicketCreate)
	mux.HandleFunc("GET /tickets/{id}", s.handleTicketGet)
	mux.HandleFunc("POST /tickets/{id}/reply", s.handleTicketReply)
	mux.HandleFunc("POST /tickets/{id}/status", s.handleTicketStatus)
	mux.HandleFunc("POST /tickets/{id}/delete", s.handleTicketDelete)
	mux.HandleFunc("POST /topics/comments/{id}/delete", s.handleTopicCommentDelete)

	mux.HandleFunc("GET /submissions", s.handleSubmitList)
	mux.HandleFunc("GET /submissions/{id}", s.handleSubmitGet)
	// 判题中的局部刷新：返回同一页模板里的结果块，由详情页脚本轮询替换。
	mux.HandleFunc("GET /submissions/{id}/live", s.handleSubmitLive)
	// 判机口径变了，旧提交不会自己改判——这一条是管理员把那条判定纠正回来的唯一动作。
	mux.HandleFunc("POST /submissions/{id}/rejudge", s.handleRejudge)

	mux.HandleFunc("GET /contests", s.handleContestList)
	mux.HandleFunc("GET /contests/new", s.handleContestNew)
	mux.HandleFunc("POST /contests", s.handleContestCreate)
	mux.HandleFunc("GET /contests/{key}", s.handleContestHome)
	mux.HandleFunc("GET /contests/{key}/edit", s.handleContestEdit)
	mux.HandleFunc("POST /contests/{key}", s.handleContestUpdate)
	mux.HandleFunc("POST /contests/{key}/delete", s.handleContestDelete)
	mux.HandleFunc("GET /contests/{key}/standings", s.handleContestStandings)
	mux.HandleFunc("GET /contests/{key}/p/{label}", s.handleContestProblemEntry)
	mux.HandleFunc("POST /contests/{key}/join", s.handleContestJoin)
	mux.HandleFunc("POST /contests/{key}/leave", s.handleContestLeave)
	mux.HandleFunc("POST /contests/{key}/teams", s.handleContestTeam)
	mux.HandleFunc("POST /contests/{key}/problems", s.handleContestProblemSave)
	mux.HandleFunc("POST /contests/{key}/problems/{problemKey}/remove", s.handleContestProblemRemove)
	mux.HandleFunc("POST /contests/{key}/problems/{problemKey}/move", s.handleContestProblemMove)
	mux.HandleFunc("POST /contests/{key}/virtual/start", s.handleVirtualStart)

	mux.HandleFunc("GET /weekly", s.handleWeekly)

	mux.HandleFunc("GET /battles", s.handleBattleList)
	mux.HandleFunc("GET /battles/new", s.handleBattleNew)
	mux.HandleFunc("POST /battles", s.handleBattleCreate)
	mux.HandleFunc("GET /battles/{id}", s.handleBattleGet)
	mux.HandleFunc("POST /battles/{id}/join", s.handleBattleJoin)
	mux.HandleFunc("POST /battles/{id}/leave", s.handleBattleLeave)
	mux.HandleFunc("POST /battles/{id}/delete", s.handleBattleDelete)
	mux.HandleFunc("GET /virtual", s.handleVirtualList)
	mux.HandleFunc("GET /virtual/{id}", s.handleVirtualGet)
	mux.HandleFunc("POST /virtual/{id}/finish", s.handleVirtualFinish)

	mux.HandleFunc("POST /judge/claim", s.handleJudgeClaim)
	mux.HandleFunc("GET /judge/submissions/{id}/cases/{ordinal}/{which}", s.handleJudgeCaseFile)
	mux.HandleFunc("POST /judge/submissions/{id}/status", s.handleJudgeStatus)
	mux.HandleFunc("POST /judge/submissions/{id}/result", s.handleJudgeResult)
	mux.HandleFunc("GET /judges", s.handleJudgeList)

	// The same URLs answer a browser with HTML, so the text API and the web UI
	// never diverge on data or permissions.
	mux.HandleFunc("GET /", s.handleHome)

	mux.HandleFunc("GET /feed", s.handleFeed)
	mux.HandleFunc("POST /feed", s.handlePostCreate)
	mux.HandleFunc("POST /feed/{id}/delete", s.handlePostDelete)
	mux.HandleFunc("POST /feed/{id}/hide", s.handlePostHide)

	mux.HandleFunc("GET /admin/site", s.handleSiteAdmin)
	mux.HandleFunc("POST /admin/site", s.handleSiteSave)
	// 测试发信：POST 才动网络，配置与收件地址都不进 URL。
	mux.HandleFunc("POST /admin/site/test-email", s.handleSiteTestEmail)
	// 积分与颜色：调参数、看预览、按管理员设的间隔自己重算。
	mux.HandleFunc("GET /admin/points", s.handleAdminPoints)
	mux.HandleFunc("POST /admin/points", s.handleAdminPointsSave)

	mux.HandleFunc("GET /messages", s.handleInbox)
	mux.HandleFunc("GET /messages/{handle}", s.handleThread)
	mux.HandleFunc("POST /messages/{handle}", s.handleSend)
	// 站内通知：谁回复了我的帖子、谁在正文里 @ 了我。
	mux.HandleFunc("GET /notifications", s.handleNotifications)
	mux.HandleFunc("POST /notifications/read", s.handleNotificationsRead)
	mux.HandleFunc("POST /settings/privacy", s.handlePrivacy)
	mux.HandleFunc("POST /checkin", s.handleCheckIn)

	mux.HandleFunc("GET /rank", s.handleRank)
	mux.HandleFunc("GET /u/{handle}", s.handleUser)
	mux.HandleFunc("GET /u/{handle}/following", s.followListHandler("following"))
	mux.HandleFunc("GET /u/{handle}/followers", s.followListHandler("followers"))
	mux.HandleFunc("POST /u/{handle}/follow", s.followHandler(true))
	mux.HandleFunc("POST /u/{handle}/unfollow", s.followHandler(false))
	mux.HandleFunc("GET /login", s.handleLoginPage)
	mux.HandleFunc("POST /login", s.handleLogin)
	mux.HandleFunc("GET /login/2fa", s.handleLogin2FAPage)
	mux.HandleFunc("POST /login/2fa", s.handleLogin2FA)
	// 忘记密码：邮件里的重置链接与两个表单页。令牌在一次成功提交后才失效。
	mux.HandleFunc("GET /forgot", s.handleForgotPage)
	mux.HandleFunc("POST /forgot", s.handleForgotPost)
	mux.HandleFunc("GET /reset", s.handleResetPage)
	mux.HandleFunc("POST /reset", s.handleResetPost)
	mux.HandleFunc("GET /register", s.handleRegisterPage)
	mux.HandleFunc("POST /register", s.handleRegister)
	// 人机验证窗里那一下勾选：只有到这里才算数，写在表单里的秒数不算。
	mux.HandleFunc("POST /verify", s.handleVerifyClick)
	mux.HandleFunc("POST /logout", s.handleLogout)

	mux.HandleFunc("GET /settings", s.handleSettings)
	mux.HandleFunc("POST /settings/profile", s.handleProfileSave)
	mux.HandleFunc("POST /settings/password", s.handlePasswordSave)
	// 配色：每个人的九格颜色，只影响他自己看到的页面。
	mux.HandleFunc("POST /settings/theme", s.handleThemeSave)
	mux.HandleFunc("POST /settings/avatar", s.handleAvatarUpload)
	mux.HandleFunc("POST /settings/cover", s.handleCoverUpload)
	mux.HandleFunc("GET /images", s.handleImagesPage)
	mux.HandleFunc("POST /images/upload", s.handleImagePostUpload)
	mux.HandleFunc("GET /images/{id}", s.handleImageGet)
	mux.HandleFunc("POST /images/{id}/delete", s.handleImageDelete)
	mux.HandleFunc("GET /settings/security", s.handleSecurityPage)
	mux.HandleFunc("POST /settings/2fa/setup", s.handleTOTPSetup)
	mux.HandleFunc("POST /settings/2fa/enable", s.handleTOTPEnable)
	mux.HandleFunc("POST /settings/2fa/disable", s.handleTOTPDisable)
	mux.HandleFunc("POST /settings/sessions/revoke-others", s.handleSessionRevokeOthers)
	mux.HandleFunc("POST /settings/sessions/{id}/revoke", s.handleSessionRevoke)
	// 重新发送验证邮件：只能给自己账号上那个已经存着的地址发，表单里没有收件地址栏。
	mux.HandleFunc("POST /settings/email/resend", s.handleResendEmail)

	// 邮件里的验证链接落在这里。GET 是因为它出自一封邮件，人手点不开一个 POST。
	mux.HandleFunc("GET /verify", s.handleVerifyEmail)

	// First-run bootstrap: the operator token cannot be presented by a browser, so
	// this pair turns it into a real web login for the admin account.
	mux.HandleFunc("GET /admin/claim", s.handleAdminClaimPage)
	mux.HandleFunc("POST /admin/claim", s.handleAdminClaim)

	mux.HandleFunc("GET /admin/perms", s.handleAdminUsers)
	mux.HandleFunc("GET /admin/perms/u/{handle}", s.handleAdminUser)
	// 改权限、改角色、改状态、注销账号之前的一次身份再确认：密码只写在这个会话上，2 分钟有效。
	mux.HandleFunc("POST /admin/perms/unlock", s.handleStepUpUnlock)
	mux.HandleFunc("POST /admin/perms/u/{handle}", s.handleAdminPermChange)
	// 批量授权：一个班一次，同一项能力同一个到期时间。
	mux.HandleFunc("POST /admin/perms/batch", s.handleAdminPermBatch)
	mux.HandleFunc("POST /admin/users/{handle}/role", s.handleAdminRoleChange)
	mux.HandleFunc("POST /admin/users/{handle}/status", s.handleAdminStatusChange)
	// 标签：别人怎么称呼这个人。要 user.manage，但不进那道 2 分钟身份确认（见 admin.go）。
	mux.HandleFunc("POST /admin/users/{handle}/tags", s.handleAdminTags)
	// 名字颜色：紫（管理员）与棕（处罚）只能在这里由管理员指定，蓝绿橙红归积分自动改。
	mux.HandleFunc("POST /admin/users/{handle}/color", s.handleAdminUserColor)
	mux.HandleFunc("POST /admin/users/{handle}/cancel", s.handleAdminCancel)
	// 批量建号：一个班 40 个学生，不该用注册表单填 40 遍。
	mux.HandleFunc("GET /admin/accounts/new", s.handleAccountsNew)
	mux.HandleFunc("POST /admin/accounts", s.handleAccountsCreate)
	mux.HandleFunc("GET /admin/stats", s.handleStats)
	mux.HandleFunc("GET /admin/plagiarism", s.handlePlagiarism)
	mux.HandleFunc("GET /admin/reports", s.handleReportsQueue)
	mux.HandleFunc("POST /admin/reports/{id}/close", s.handleReportClose)
	mux.HandleFunc("POST /reports", s.handleReportCreate)
	mux.HandleFunc("POST /u/{handle}/block", s.handleBlock)
	mux.HandleFunc("POST /u/{handle}/unblock", s.handleUnblock)
	// IP 封禁与按地址流量：来源全是 127.0.0.1 时这一页会自动收起（见 ipFeatureOn）。
	mux.HandleFunc("GET /admin/ips", s.handleIPs)
	mux.HandleFunc("POST /admin/ips/ban", s.handleIPBanAdd)
	mux.HandleFunc("POST /admin/ips/unban/{ip}", s.handleIPBanRemove)
	// 动态限流：四个桶的配额、手动标记与解除（见 ratelimit.go）。
	mux.HandleFunc("POST /admin/ips/rate", s.handleIPRateSave)
	mux.HandleFunc("POST /admin/ips/marks", s.handleIPMarkAdd)
	mux.HandleFunc("POST /admin/ips/marks/{ip}/remove", s.handleIPMarkRemove)
	// 审计流水：只读，按 ip.manage 放行（能看安全态势的人）。
	mux.HandleFunc("GET /admin/audit", s.handleAudit)
	mux.HandleFunc("POST /problems/{key}/submit", s.handleSubmitForm)
	mux.HandleFunc("GET /static/{name}", s.handleStatic)
	return s.wrap(mux)
}

func (s *Server) notFound(w http.ResponseWriter, r *http.Request) {
	s.errorPage(w, r, http.StatusNotFound, "没有这个页面："+r.URL.Path)
}

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 500*time.Millisecond)
	defer cancel()
	if err := s.db.PingContext(ctx); err != nil {
		http.Error(w, "database unreachable\n", http.StatusServiceUnavailable)
		return
	}
	// A health check is read by a supervisor, not by a person, so it stays one
	// line of text. Everything a human reads is HTML.
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write([]byte("ok\n"))
}

func (s *Server) handleAbout(w http.ResponseWriter, r *http.Request) {
	// 这一页写着数据目录、库文件路径、版本与完整路由表：运维找页面时有用，匿名访客
	// 没有理由拿到一份部署地图。门槛与站点设置同一把钥匙，页脚链接也只对这些人出现。
	a, ok := s.requirePerm(w, r, permSiteSettings)
	if !ok {
		return
	}
	uptime := time.Since(s.started).Truncate(time.Second)
	mode, err := s.db.JournalMode(r.Context())
	if err != nil {
		s.respondError(w, r, http.StatusInternalServerError, "database: "+err.Error())
		return
	}
	counts, err := s.db.Counts(r.Context())
	if err != nil {
		s.respondError(w, r, http.StatusInternalServerError, "database: "+err.Error())
		return
	}

	// The inventory is what an operator reads when they forget a route, so it
	// lives here rather than in a document that can drift.
	routes := []string{
		"  GET  /                        首页：站名 + 首页语 + 动态 + 最新题目",
		"  GET  /search                  全局搜索：题目、文章、题单、用户（?q=，每类前 10 条）",
		"  GET  /problems                题库列表（?q= &limit= &after=）",
		"  GET  /problems/{key}          题面 + 样例 + 提交表单",
		"  GET  /problems/new            出题表单（problem.create）",
		"  POST /problems                建题（problem.create）",
		"  GET  /problems/{key}/edit     改题表单（owner 或 problem.edit.any）",
		"  POST /problems/{key}          保存题目（owner 或 problem.edit.any）",
		"  POST /problems/{key}/delete   删题（owner 或 problem.edit.any）",
		"  GET  /problems/{key}/cases    用例管理页（owner 或 testcase.manage）",
		"  POST /problems/{key}/cases    加一条用例",
		"  POST /problems/{key}/cases/upload  批量导入用例 zip",
		"  GET  /problems/{key}/cases/download  下载全部用例 zip（与导入同格式）",
		"  POST /problems/{key}/cases/{id}/edit|delete  改用例 / 删用例",
		"  POST /problems/{key}/cases/batch   批量改分值与捆绑（一次保存整张表）",
		"  POST /problems/{key}/cases/wipe    清空用例",
		"  POST /problems/{key}/judge_program 保存这道题的判题器或交互器（judge_program.edit）",
		"  GET  /problems/{key}/cases/{name}/{in|out}  用例正文（样例公开）",
		"  GET  /problems/{key}/topics  这道题的求助贴；从这里发帖会自动带上题号",
		"  POST /problems/{key}/submit   提交代码",
		"  GET  /contests                比赛列表（?q= &after= &limit=）",
		"  GET  /contests/{key}          比赛主页：时间、赛制、题目（成员看得到）",
		"  GET  /contests/new            建比赛（contest.create）",
		"  POST /contests                创建比赛",
		"  GET  /contests/{key}/edit     改比赛与挂题（owner 或 contest.manage.any）",
		"  POST /contests/{key}          保存比赛",
		"  POST /contests/{key}/delete   删除比赛（名单与挂题一起没，历史提交保留）",
		"  POST /contests/{key}/problems 挂题 / 改比赛内分值与题号",
		"  POST /contests/{key}/problems/{problemKey}/remove|move  移下 / 调顺序",
		"  POST /contests/{key}/join         加入（私有赛要码）；/leave 退出",
		"  POST /contests/{key}/teams        建队 / 入队 / 退队",
		"  GET  /contests/{key}/standings    该比赛独立榜（OI 取最后一次且赛中不出榜，IOI 取最高分，ACM 首过+罚时）",
		"  GET  /contests/{key}/p/{题号}      比赛内题号入口，带上比赛归属",
		"  GET  /submissions             提交列表（?user= &problem= &status=）",
		"  GET  /submissions/{id}        结果；判题中逐用例行一条条冒出来（页面内局部刷新）",
		"  GET  /submissions/{id}/live   判题中的局部刷新块（详情页脚本轮询，不再整页刷新）",
		"  POST /submissions/{id}/rejudge 重新判题（要 submission.rejudge）：退回队列，清掉上一次的判定与逐用例",
		"  GET  /objective               客观题列表；POST /objective/{id}/answer 交卷（服务端即时判分）",
		"  GET  /feed                    动态（?user= &after= &limit=）；POST /feed 发一条",
		"  GET  /topics                  社区贴列表（?q= &after= &limit=）；/topics/new 发帖",
		"  GET  /topics/{id}             帖子正文与评论；POST /topics/{id}/delete 删帖（本人或 topic.moderate）",
		"  POST /topics/{id}/comment     发表评论（登录用户，一小时 60 条）",
		"  POST /topics/{id}/vote        投票（登录用户，一人一票、可改）",
		"  POST /topics/comments/{id}/delete  删评论（本人或 topic.moderate）",
		"  GET  /chat                    群聊房间列表；POST /chat 开房（登录，一小时 5 个）",
		"  GET  /chat/{id}               房间消息；POST /chat/{id} 发言（登录，一分钟 30 句）",
		"  GET  /clipboard               个人剪贴板（登录）；POST 新建，POST /clipboard/{id} 保存，/delete 删除",
		"  GET  /tickets                 工单列表：普通用户看自己的，持 ticket.handle 的看队列",
		"  GET  /tickets/new             提交工单（申诉 / 故障建议 / 举报 / 账号 / 其他）",
		"  GET  /tickets/{id}            工单详情与流水（只有作者与处理人读得到）",
		"  POST /tickets/{id}/reply      追问或回复（登录用户，一小时 30 条）",
		"  POST /tickets/{id}/status     改状态（处理人任意；作者只能关自己的单）",
		"  POST /tickets/{id}/delete     删工单（ticket.handle）",
		"  GET  /attachments/{id}        题目/工单附件下载：按所属对象重新鉴权，图片 inline、其余 attachment",
		"  POST /feed/{id}/delete        删动态（本人，或持 feed.moderate 删别人的）",
		"  POST /feed/{id}/hide          隐藏/恢复动态（feed.moderate）",
		"  GET  /rank                    排行榜",
		"  GET  /u/{handle}              个人主页：简介 + 动态 + 战绩 + 连续打卡",
		"  GET  /u/{handle}/following    关注列表；/followers 粉丝",
		"  POST /u/{handle}/follow       关注；/unfollow 取消",
		"  GET  /messages                私信收件箱；/messages/{handle} 一对一对话",
		"  GET  /notifications           站内通知：回复我的帖子、在帖子/动态里 @ 我的人；POST /notifications/read 全部标为已读",
		"  POST /messages/{handle}       发一条私信（受收信策略限制）",
		"  GET  /login /register         登录 / 注册",
		"  GET  /forgot                  忘记密码：填邮箱，收一条 30 分钟一次性的重置链接（发信要配 SMTP）",
		"  GET  /reset?token=…           邮件里的重置链接；POST /reset 改成新密码并踢掉全部会话",
		"  POST /verify                  人机验证窗里那一下勾选：等待没结束就不认，令牌一次性的",
		"  GET  /settings                个人资料、密码、私信策略、配色、邮箱验证状态",
		"  POST /settings/theme          保存自己那九格颜色与明暗模式：只有他本人看到的页面跟着变",
		"  POST /settings/email/resend   重新发送验证邮件（只发给自己账号上的地址，旧链接作废）",
		"  GET  /verify?token=…          邮件里的验证链接：点一次生效，用过或过期就说清楚",
		"  POST /checkin                 每日打卡（漏卡 n 天扣 3^n 连续天数）",
		"  GET  /admin/site              站点设置 + 运行状态（磁盘各部分、评测队列、评测机）（site.settings）",
		"  POST /admin/site              保存站点设置：功能开关 + 提交速率两道闸 + 发信（SMTP）配置",
		"  POST /admin/site/test-email   按表单里刚填的值发一封测试邮件，失败原因原样显示在这一页",
		"  GET  /admin/points            积分与颜色：四个维度的单位分与上限、衰减、重算间隔、档位门槛（site.settings）",
		"  POST /admin/points            保存参数 / 只重算 / 保存并立即重算，页面下面是分值从高到低的预览",
		"  GET  /admin/claim             首次接管：用运维令牌给 admin 账号设网页密码（令牌用一次即作废，下一枚打印在日志）",
		"  GET  /admin/perms             权限控制台（permission.manage）",
		"  GET  /admin/stats             站点统计：人数、提交、人均、判定分布、GET/POST 请求量（stats.view）",
		"  GET  /admin/ips              IP 封禁、动态限流配额、被标记地址与按地址流量 Top20（ip.manage）",
		"  POST /admin/ips/ban          封一个 IP 或 CIDR 网段（整站拦死）",
		"  POST /admin/ips/unban/{ip}   解封",
		"  POST /admin/ips/rate         保存四个窗口的配额（1s / 1min / 1h / 1day）",
		"  POST /admin/ips/marks        手动标记一个地址：1 KB/s、同时 1 个请求",
		"  POST /admin/ips/marks/{ip}/remove  解除标记",
		"  GET  /admin/audit            安全审计流水（ip.manage）：谁在什么时候动了谁的权限、账号、题目与站点设置；只读、只追加",
		"  POST /admin/perms/u/{handle}  授予/撤销/清除单项能力（要 2 分钟内确认过身份）",
		"  POST /admin/perms/batch       批量授予/收回/恢复默认；可带有效天数（留空=永久）",
		"  POST /admin/perms/unlock      改权限、改角色、改状态、注销之前的身份再确认：密码只写在这个会话上",
		"  POST /admin/users/{handle}/role|status  改角色 / 封禁解禁（超级管理员除外）",
		"  POST /admin/users/{handle}/cancel  注销账号：抹掉身份、释放用户名，记录留着署名成封禁用户",
		"  POST /admin/users/{handle}/tags  改这个人名字后面的标签，形如 admin [作弊者]（user.manage）",
		"  POST /admin/users/{handle}/color  手动指定名字颜色：紫（管理员）、棕（处罚），或放回跟着积分走",
		"  GET  /admin/accounts/new      批量建号表单（user.manage）",
		"  POST /admin/accounts          一次建一批：名单模式或前缀+个数模式，初始密码只在这页出现一次",
		"  GET  /judges                  判机框列表（judge.view）",
		"  GET  /docs                    使用说明（公开）",
		"  GET  /updates                 更新日志（公开）",
		"  GET  /sitemap.xml             公开题目与比赛的站点地图",
		"  GET  /healthz                 探活",
		"",
		"  判机内部协议（只有判机令牌能用，网页上没有入口）：",
		"  POST /judge/claim             心跳 + 领取工单",
		"  GET  /judge/submissions/{id}/cases/{ordinal}/{in|out}?judge=NAME  取这条工单的用例正文",
		"  POST /judge/submissions/{id}/status|result  逐用例回报 / 终局结果",
	}

	s.page(w, r, http.StatusOK, "运行概览", "about", a.viewer(), msgOf(r), map[string]any{
		"Uptime":   uptime.String(),
		"Go":       runtime.Version(),
		"Platform": runtime.GOOS + "/" + runtime.GOARCH,
		"Listen":   s.cfg.Addr,
		"Data":     s.cfg.DataDir,
		"DB":       s.db.Path,
		"Journal":  mode,
		"Counts":   counts,
		"Routes":   routes,
	})
}

type recorded struct {
	http.ResponseWriter
	status int
	bytes  int
}

func (r *recorded) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func (r *recorded) Write(p []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	n, err := r.ResponseWriter.Write(p)
	r.bytes += n
	return n, err
}

// Access logging is deliberately quiet: only failures and latency outliers are
// written out, so the log cannot dominate request cost.
func (s *Server) logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		s.hits.note(r.Method)
		rec := &recorded{ResponseWriter: w}
		defer func() {
			if p := recover(); p != nil {
				s.log.Error("panic", "path", r.URL.Path, "panic", p)
				if rec.status == 0 {
					s.respondError(rec.ResponseWriter, r, http.StatusInternalServerError, "internal error")
				}
				return
			}
			dur := time.Since(start)
			status := rec.status
			if status == 0 {
				status = http.StatusOK
			}
			// 运维令牌在这里结算：一次请求可能问好几遍"这是谁"，而那一串只值一次动作，
			// 所以核对是只读的，用掉与生成下一枚统一安排在响应写完之后（见 admintoken.go）。
			s.settleAdminToken(r, status)
			if s.cfg.Verbose || status >= 400 || dur > 50*time.Millisecond {
				s.log.Info("req",
					"method", r.Method,
					"path", r.URL.Path,
					"status", status,
					"ms", float64(dur.Microseconds())/1000,
					"bytes", rec.bytes,
				)
			}
		}()
		next.ServeHTTP(rec, r)
	})
}

// wrap orders the chain: log first so a rejected request is still recorded,
// then the CSRF gate, then the handler. The security headers are set here, on
// the same outermost layer, so an error page and a static file get them too.
func (s *Server) wrap(next http.Handler) http.Handler {
	// guardIP 在最外层：一个被 IP 挡掉的请求仍然要进日志和流量统计，
	// 管理员正是因为看见那一大片被拒的请求才会去封。
	h := gzipResponses(s.logRequests(s.guardIP(s.cacheActor(s.guardCSRF(next)))))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Markdown 已经过滤 HTML 与危险协议，这三项是第二道闸：不许浏览器猜类型、
		// 不许别的站点把页面框进去、跨站跳转时不带完整来源。
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "same-origin")
		h.ServeHTTP(w, r)
	})
}
