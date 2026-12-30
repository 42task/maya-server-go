package main

type feedbackInput struct {
	key, content            string
	parent, title, category any
}

func parseFeedback(body M) feedbackInput {
	data := feedbackInput{content: communityText(body["content"], 3, 500, true)}
	if data.content == "" {
		fail(422, "INVALID_DESIGN_FEEDBACK", "留言须为 3–500 个有效字符")
	}
	data.key = submissionKey(body["submissionId"], "留言")
	if parent := body["parentId"]; parent != nil {
		if !idRE.MatchString(text(parent)) {
			fail(422, "INVALID_DESIGN_FEEDBACK_PARENT", "回复目标无效")
		}
		if body["title"] != nil {
			fail(422, "INVALID_DESIGN_FEEDBACK_TITLE", "回复只需填写正文")
		}
		if body["category"] != nil {
			categoryInvalid()
		}
		data.parent = parent
	} else {
		data.title = communityText(body["title"], 1, 60, false)
		if data.title == "" {
			fail(422, "INVALID_DESIGN_FEEDBACK_TITLE", "标题须为 1–60 个有效字符")
		}
		data.category = "discussion"
		if v, present := body["category"]; present {
			data.category = checkCategory(v)
		}
	}
	return data
}

func (c *C) feedbackItem(id string) M {
	r := c.one("SELECT "+feedbackFields+" FROM game_design_feedback f WHERE f.id=? AND f.deleted_at IS NULL", id)
	if r == nil {
		feedbackMissing()
	}
	return ownFeedback(r)
}

func (c *C) submitFeedback(uid string) M {
	input := parseFeedback(c.Body)
	var m moderationAttempt
	c.tx(func(t *C) {
		owner := t.feedbackPlayer(uid, true)
		if !t.hasGlassesBinding(uid) {
			fail(403, "DESIGN_FEEDBACK_BINDING_REQUIRED", "绑定眼镜后即可参与游戏设计")
		}
		prev := t.one("SELECT "+feedbackFields+",f.deleted_at FROM game_design_feedback f WHERE user_id=? AND submission_id=?", uid, input.key)
		if prev != nil {
			if prev["deleted_at"] != nil {
				feedbackMissing()
			}
			m.item = ownFeedback(prev)
			if input.title != m.item["title"] || input.category != m.item["category"] ||
				input.content != m.item["content"] || input.parent != m.item["parentId"] {
				fail(409, "DESIGN_FEEDBACK_SUBMISSION_CONFLICT", "提交编号已用于另一条留言")
			}
			return
		}
		if input.parent != nil {
			parent := t.one(`SELECT f.id FROM game_design_feedback f JOIN game_user u ON u.id=f.user_id
                WHERE f.id=? AND u.appid=? AND f.parent_id IS NULL AND `+approvedFilter+" FOR SHARE OF f", input.parent, t.AppID)
			if parent == nil {
				fail(404, "DESIGN_FEEDBACK_PARENT_NOT_FOUND", "可回复的留言不存在")
			}
		}
		id := randomHex(16)
		m.id, m.nickname, m.openID = randomHex(16), text(owner["nickname"]), text(owner["openid"])
		t.exec(`INSERT INTO game_design_feedback
            (id,user_id,submission_id,nickname,title,category,content,parent_id,attempt_id,lease_expires_at,created_at)
            VALUES (?,?,?,?,?,?,?,?,?,UTC_TIMESTAMP(3)+INTERVAL 90 SECOND,UTC_TIMESTAMP(3))`,
			id, uid, input.key, m.nickname, input.title, input.category, input.content, input.parent, m.id)
		m.item = t.feedbackItem(id)
	})
	return c.finishFeedback(m)
}

func (c *C) finishFeedback(m moderationAttempt) M {
	// Existing submissions and manual decisions skip the provider call.
	if m.id == "" {
		return m.item
	}
	id := text(m.item["id"])
	status := c.moderate(m, "approved")
	c.tx(func(t *C) {
		t.exec(`UPDATE game_design_feedback SET status=?,attempt_id=NULL,lease_expires_at=NULL,
            published_at=IF(?='approved',UTC_TIMESTAMP(3),NULL)
            WHERE id=? AND deleted_at IS NULL AND status='pending' AND attempt_id=? AND lease_expires_at>UTC_TIMESTAMP(3)`,
			status, status, id, m.id)
		m.item = t.feedbackItem(id)
	})
	return m.item
}

func (c *C) reviewFeedback() any {
	s := c.admin()
	id := validID(c.R.PathValue("id"))
	action := c.R.PathValue("action")
	switch action {
	case "retry":
		c.limit("design-feedback-review:"+s.Hash, 20, 60)
	case "approve", "reject":
	default:
		fail(404, "NOT_FOUND", "接口不存在")
	}
	var m moderationAttempt
	c.tx(func(t *C) {
		row := t.one("SELECT "+feedbackFields+",u.openid,"+retryableExpr+` AS retryable
            FROM game_design_feedback f JOIN game_user u ON u.id=f.user_id
            WHERE f.id=? AND u.appid=? AND f.deleted_at IS NULL FOR UPDATE OF f`, id, t.AppID)
		if row == nil {
			feedbackMissing()
		}
		if action == "retry" && num(row["retryable"]) == 0 || action != "retry" && row["status"] != "review" {
			fail(409, "DESIGN_FEEDBACK_STATE_CONFLICT", "留言的审核状态已变化，请刷新后重试")
		}
		if action == "retry" {
			m.id, m.nickname, m.openID = randomHex(16), text(row["nickname"]), text(row["openid"])
			t.exec(`UPDATE game_design_feedback SET status='pending',attempt_id=?,lease_expires_at=UTC_TIMESTAMP(3)+INTERVAL 90 SECOND
                WHERE id=?`, m.id, id)
		} else {
			status := "rejected"
			if action == "approve" {
				status = "approved"
			}
			t.exec(`UPDATE game_design_feedback SET status=?,published_at=IF(?='approved',UTC_TIMESTAMP(3),NULL)
                WHERE id=? AND status='review'`, status, status, id)
		}
		t.exec("INSERT INTO game_admin_audit(actor_session,action,target_id,reason) VALUES (?,?,?,'')", s.Hash, "design_feedback_"+action, id)
		m.item = t.feedbackItem(id)
	})
	return M{"item": c.finishFeedback(m)}
}

func (c *C) deleteFeedback() any {
	uid := c.feedbackAuthor("delete", 20)
	id := c.threadID()
	c.tx(func(t *C) {
		t.feedbackPlayer(uid, false)
		row := t.one("SELECT deleted_at,parent_id FROM game_design_feedback WHERE id=? AND user_id=? FOR UPDATE", id, uid)
		if row == nil {
			feedbackMissing()
		}
		if row["deleted_at"] != nil {
			return
		}
		if row["parent_id"] != nil {
			t.exec("UPDATE game_design_feedback SET deleted_at=UTC_TIMESTAMP(3),attempt_id=NULL,lease_expires_at=NULL WHERE id=?", id)
		} else {
			// The parent lock conflicts with the shared lock taken when replying.
			t.exec(`UPDATE game_design_feedback f SET f.deleted_at=UTC_TIMESTAMP(3),f.attempt_id=NULL,f.lease_expires_at=NULL
                WHERE f.deleted_at IS NULL AND (f.id=? OR f.parent_id=?)
                AND EXISTS (SELECT 1 FROM game_user u WHERE u.id=f.user_id AND u.appid=?)`, id, id, t.AppID)
		}
	})
	return M{"ok": true}
}

func (c *C) reactFeedback() any {
	uid := c.feedbackAuthor("reaction", 30)
	id := validID(c.R.PathValue("id"))
	choice, ok := c.Body["reaction"]
	if !ok || (choice != nil && choice != "like" && choice != "dislike") {
		fail(422, "INVALID_DESIGN_FEEDBACK_REACTION", "请选择赞、踩或取消评价")
	}
	var result M
	c.tx(func(t *C) {
		t.feedbackPlayer(uid, false)
		row := t.one(`SELECT f.id FROM game_design_feedback f JOIN game_user u ON u.id=f.user_id
            WHERE f.id=? AND u.appid=? AND `+approvedFilter+`
              AND (f.parent_id IS NULL OR EXISTS (
                SELECT 1 FROM game_design_feedback p JOIN game_user a ON a.id=p.user_id
                WHERE p.id=f.parent_id AND a.appid=u.appid AND p.parent_id IS NULL AND p.status='approved'
                AND p.published_at IS NOT NULL AND p.deleted_at IS NULL
              )) FOR UPDATE OF f`, id, t.AppID)
		if row == nil {
			feedbackMissing()
		}
		if choice == nil {
			t.exec("DELETE FROM game_design_feedback_reaction WHERE feedback_id=? AND user_id=?", id, uid)
		} else {
			t.exec("INSERT INTO game_design_feedback_reaction(feedback_id,user_id,reaction) VALUES (?,?,?) ON DUPLICATE KEY UPDATE reaction=?", id, uid, choice, choice)
		}
		result = feedbackReactionView(t.one("SELECT f.id,"+reactionFields+" FROM game_design_feedback f WHERE f.id=?", uid, id))
	})
	return result
}
