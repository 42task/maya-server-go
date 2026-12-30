package main

import "golang.org/x/text/unicode/norm"

const (
	feedbackPath   = "/games/{gameId}/design-feedback"
	reviewPath     = "/admin/design-feedback"
	feedbackFields = "f.id,f.nickname,f.title,f.category,f.content,f.created_at,f.status,f.parent_id"
	authorFields   = feedbackFields + ",f.user_id,u.avatar_hash"
	visibleFields  = feedbackFields + ",f.user_id,f.avatar_hash"
	reactionFields = `(SELECT COUNT(*) FROM game_design_feedback_reaction r WHERE r.feedback_id=f.id AND r.reaction='like') AS likes,
        (SELECT COUNT(*) FROM game_design_feedback_reaction r WHERE r.feedback_id=f.id AND r.reaction='dislike') AS dislikes,
        (SELECT r.reaction FROM game_design_feedback_reaction r WHERE r.feedback_id=f.id AND r.user_id=?) AS my_reaction`
	approvedFilter = "f.status='approved' AND f.published_at IS NOT NULL AND f.deleted_at IS NULL"
	categoryFilter = " AND (f.category=? OR (f.category IS NULL AND ?='discussion'))"
	retryableExpr  = "(f.status='error' OR (f.status='pending' AND f.lease_expires_at<=UTC_TIMESTAMP(3)))"
)

func (a *App) feedbackRoutes() {
	a.route("GET", feedbackPath, func(c *C) any {
		return c.feedbackBoard(c.feedbackViewer("read", 60), false, false)
	})
	a.route("GET", feedbackPath+"/{id}/replies", func(c *C) any {
		return c.feedbackReplies(c.feedbackViewer("read", 60))
	})
	a.route("POST", feedbackPath+"/search", func(c *C) any {
		return c.feedbackBoard(c.feedbackViewer("search", 30), true, false)
	})
	a.route("POST", feedbackPath, func(c *C) any {
		item := c.submitFeedback(c.feedbackAuthor("write", 5))
		if item["parentId"] != nil {
			item["canDelete"] = true
		}
		return M{"item": item}
	})
	a.route("DELETE", feedbackPath+"/{id}", (*C).deleteFeedback)
	a.route("POST", feedbackPath+"/{id}/reaction", (*C).reactFeedback)
	a.route("GET", reviewPath, (*C).feedbackQueue)
	a.route("GET", reviewPath+"/board", func(c *C) any {
		return c.feedbackBoard(c.admin().UserID, false, true)
	})
	a.route("GET", reviewPath+"/{id}/replies", func(c *C) any {
		return c.feedbackReplies(c.admin().UserID)
	})
	a.route("POST", reviewPath, func(c *C) any {
		s := c.admin()
		c.limit("design-feedback-write:"+s.UserID, 5, 60)
		return M{"item": c.submitFeedback(s.UserID)}
	})
	a.route("POST", reviewPath+"/search", func(c *C) any {
		s := c.admin()
		c.limit("design-feedback-search-admin:"+s.Hash, 30, 60)
		return c.feedbackBoard(s.UserID, true, true)
	})
	a.route("POST", reviewPath+"/{id}/{action}", (*C).reviewFeedback)
}

func (c *C) feedbackAuthor(action string, count int) string {
	c.requireGame()
	s, _ := c.account("mini")
	c.limit("design-feedback-"+action+":"+s.UserID, count, 60)
	return s.UserID
}

func (c *C) feedbackViewer(action string, count int) string {
	if c.R.Header.Values("Authorization") != nil {
		return c.feedbackAuthor(action, count)
	}
	c.requireGame()
	c.ipLimit("design-feedback-"+action+"-anonymous", count)
	return ""
}

func feedbackMissing() { fail(404, "DESIGN_FEEDBACK_NOT_FOUND", "留言不存在") }

func categoryInvalid() {
	fail(422, "INVALID_DESIGN_FEEDBACK_CATEGORY", "请选择有效的帖子分类")
}

func (c *C) threadID() string {
	id := c.R.PathValue("id")
	if !idRE.MatchString(id) {
		feedbackMissing()
	}
	return id
}

func checkCategory(value any) string {
	switch text(value) {
	case "discussion", "gameplay", "idea", "bug", "improvement", "playtest", "help":
		return text(value)
	default:
		categoryInvalid()
		return ""
	}
}

func (c *C) feedbackPlayer(uid string, lock bool) M {
	q := "SELECT openid,nickname FROM game_user WHERE id=? AND appid=?"
	if lock {
		q += " FOR UPDATE"
	}
	owner := c.one(q, uid, c.AppID)
	if text(owner["openid"]) == "" {
		fail(401, "LOGIN_REQUIRED", "账号不存在，请重新登录")
	}
	return owner
}

func ownFeedback(r M) M {
	category := r["category"]
	if r["parent_id"] != nil {
		category = nil
	} else if category == nil {
		category = "discussion"
	}
	return M{"id": r["id"], "title": r["title"], "category": category, "content": r["content"],
		"status": r["status"], "parentId": r["parent_id"], "createdAt": iso(date(r["created_at"]))}
}

func feedbackReactionView(r M) M {
	return M{"id": r["id"], "likes": num(r["likes"]), "dislikes": num(r["dislikes"]), "myReaction": r["my_reaction"]}
}

func publicFeedback(r M, uid string) M {
	item := feedbackReactionView(r)
	item["nickname"] = publicNickname(text(r["nickname"]))
	item["avatarUrl"] = avatarURL(r["avatar_hash"], str(r["user_id"]))
	item["content"], item["createdAt"] = r["content"], iso(date(r["created_at"]))
	if r["parent_id"] == nil {
		item["title"], item["category"], item["replyCount"] = r["title"], r["category"], num(r["reply_count"])
		if item["category"] == nil {
			item["category"] = "discussion"
		}
	} else {
		item["canDelete"] = uid != "" && str(r["user_id"]) == uid
	}
	return item
}

func (c *C) feedbackBoard(uid string, search, admin bool) M {
	pos := c.communityParam("cursor")
	filters := []string{"board"}
	where := ""
	args := []any{c.AppID}
	if search {
		pos = c.Body["cursor"]
		term := communityText(c.Body["query"], 1, 60, false)
		if term == "" {
			fail(422, "INVALID_DESIGN_FEEDBACK_SEARCH", "搜索关键词须为 1–60 个有效字符")
		}
		if phone := normalizePhone(norm.NFKC.String(term)); phone != "" {
			if uid == "" {
				fail(401, "DESIGN_FEEDBACK_SEARCH_LOGIN_REQUIRED", "请先微信登录后搜索手机号")
			}
			filters = []string{"search", "phone", phone}
			where = " AND u.phone_verified_at IS NOT NULL AND u.phone=?"
			args = append(args, phone)
		} else {
			filters = []string{"search", "text", term}
			where = ` AND (LOCATE(?,COALESCE(f.title,LEFT(TRIM(SUBSTRING_INDEX(f.content,CHAR(10),1)),60)))>0
                OR LOCATE(?,f.nickname)>0)`
			args = append(args, term, term)
		}
	}
	if !admin {
		v := c.communityParam("category")
		present := v != nil
		if search {
			v, present = c.Body["category"]
		}
		if present {
			category := checkCategory(v)
			where += categoryFilter
			filters = append(filters, "category", category)
			args = append(args, category, category)
		}
	}
	var viewer any
	if uid != "" {
		c.feedbackPlayer(uid, false)
		viewer = uid
	}
	cursor := c.pageCursor("design-feedback", filters...)
	boundary, values := cursor.boundary(pos, "f.created_at", "f.id")
	args = append(args, values...)
	args = append(args, c.AppID, viewer, c.AppID)
	// Limit heads before the lateral joins. One extra head/reply determines
	// whether a signed continuation is necessary without a separate count.
	rows := c.query(`WITH heads AS (
        SELECT `+authorFields+` FROM game_design_feedback f JOIN game_user u ON u.id=f.user_id
        WHERE u.appid=? AND f.parent_id IS NULL AND `+approvedFilter+where+boundary+`
        ORDER BY f.created_at DESC,f.id DESC LIMIT 41
    ), visible AS (
        SELECT * FROM heads
        UNION ALL
        SELECT preview.* FROM heads h JOIN LATERAL (
            SELECT `+authorFields+` FROM game_design_feedback f JOIN game_user u ON u.id=f.user_id
            WHERE u.appid=? AND f.parent_id=h.id AND `+approvedFilter+`
            ORDER BY f.created_at DESC,f.id DESC LIMIT 11
        ) preview ON TRUE
    )
    SELECT `+visibleFields+","+reactionFields+`,
        CASE WHEN f.parent_id IS NULL THEN (
            SELECT COUNT(*) FROM game_design_feedback r JOIN game_user a ON a.id=r.user_id
            WHERE r.parent_id=f.id AND r.status='approved' AND r.published_at IS NOT NULL AND r.deleted_at IS NULL AND a.appid=?
        ) END AS reply_count
    FROM visible f ORDER BY f.created_at DESC,f.id DESC`, args...)
	heads := []M{}
	replies := map[string][]M{}
	for _, r := range rows {
		item := publicFeedback(r, uid)
		if parent := text(r["parent_id"]); parent != "" {
			replies[parent] = append(replies[parent], item)
		} else {
			heads = append(heads, item)
		}
	}
	page := cursor.page(heads, 40, "createdAt")
	for _, head := range page["items"].([]M) {
		id := text(head["id"])
		preview := c.pageCursor("design-feedback", "replies", id).page(replies[id], 10, "createdAt")
		head["replies"], head["nextReplyCursor"] = preview["items"], preview["nextCursor"]
	}
	mine := []M{}
	if uid != "" {
		for _, r := range c.query("SELECT "+feedbackFields+` FROM game_design_feedback f
            WHERE f.user_id=? AND f.deleted_at IS NULL ORDER BY f.created_at DESC,f.id DESC LIMIT 20`, uid) {
			item := ownFeedback(r)
			if item["parentId"] != nil {
				item["canDelete"] = true
			}
			mine = append(mine, item)
		}
	}
	page["mine"], page["canPost"] = mine, uid != "" && c.hasGlassesBinding(uid)
	return page
}

func (c *C) feedbackReplies(uid string) M {
	id := c.threadID()
	var viewer any
	if uid != "" {
		c.feedbackPlayer(uid, false)
		viewer = uid
	}
	cursor := c.pageCursor("design-feedback", "replies", id)
	boundary, values := cursor.boundary(c.communityParam("cursor"), "f.created_at", "f.id")
	rows := c.query(`WITH parent AS (
        SELECT p.id FROM game_design_feedback p JOIN game_user a ON a.id=p.user_id
        WHERE p.id=? AND a.appid=? AND p.parent_id IS NULL AND p.status='approved' AND p.published_at IS NOT NULL AND p.deleted_at IS NULL
    )
    SELECT `+visibleFields+","+reactionFields+` FROM parent p
    LEFT JOIN LATERAL (
        SELECT `+authorFields+` FROM game_design_feedback f JOIN game_user u ON u.id=f.user_id
        WHERE u.appid=? AND f.parent_id=p.id AND `+approvedFilter+boundary+`
        ORDER BY f.created_at DESC,f.id DESC LIMIT 11
    ) f ON TRUE
    ORDER BY f.created_at DESC,f.id DESC`, append([]any{id, c.AppID, viewer, c.AppID}, values...)...)
	if len(rows) == 0 {
		feedbackMissing()
	}
	// A visible parent without replies yields one null-extended row.
	var replies []M
	for _, r := range rows {
		if r["id"] != nil {
			replies = append(replies, publicFeedback(r, uid))
		}
	}
	return cursor.page(replies, 10, "createdAt")
}

func (c *C) feedbackQueue() any {
	c.admin()
	filter := " AND f.status IN ('pending','review','error') AND (f.parent_id IS NULL OR p.id IS NOT NULL)"
	order := "CASE WHEN f.status='review' THEN 0 WHEN " + retryableExpr + " THEN 1 ELSE 2 END, f.created_at ASC,f.id ASC"
	args := []any{c.AppID}
	if v := c.communityParam("category"); v != nil {
		category := checkCategory(v)
		filter = " AND f.parent_id IS NULL" + categoryFilter
		order = "f.created_at DESC,f.id DESC"
		args = append(args, category, category)
	}
	rows := c.query("SELECT "+feedbackFields+","+retryableExpr+` AS retryable,
        p.title AS parent_title,p.content AS parent_content
        FROM game_design_feedback f JOIN game_user u ON u.id=f.user_id
        LEFT JOIN game_design_feedback p ON p.id=f.parent_id AND p.deleted_at IS NULL
        WHERE u.appid=? AND f.deleted_at IS NULL`+filter+" ORDER BY "+order+" LIMIT ?", append(args, limitParam(c, 50, 100))...)
	for i, r := range rows {
		item := ownFeedback(r)
		item["nickname"], item["retryable"] = r["nickname"], num(r["retryable"]) != 0
		item["parentTitle"], item["parentContent"] = r["parent_title"], r["parent_content"]
		rows[i] = item
	}
	return M{"items": rows}
}
