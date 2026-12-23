package http

import (
	todoservice "backend/internal/service/todo"
	"backend/pkg/errcode"
	"backend/pkg/pagination"
	"backend/pkg/request"
	"backend/pkg/resp"

	"github.com/gin-gonic/gin"
)

type UserTodoHandler struct {
	svc todoservice.Service
}

func NewUserTodoHandler(svc todoservice.Service) *UserTodoHandler {
	return &UserTodoHandler{svc: svc}
}

type createTodoReq struct {
	Title string `json:"title" binding:"required,min=1,max=200"`
}

// updateTodoReq 是 PATCH 请求体：两个字段都是可选的指针，
// 用于区分「未提供（nil，保持原值）」与「显式传值（含 done=false）」。
type updateTodoReq struct {
	Title *string `json:"title" binding:"omitempty,min=1,max=200"`
	Done  *bool   `json:"done"`
}

type todoIDParam struct {
	ID string `uri:"id" binding:"required,uuid"`
}

// List GET /api/v1/user/todos
func (h *UserTodoHandler) List(c *gin.Context) {
	userID, ok := mustUserID(c)
	if !ok {
		return
	}

	page := pagination.ParseQuery(c)
	list, e := h.svc.List(c.Request.Context(), userID, page)
	if e != nil {
		failDomain(c, e)
		return
	}
	resp.OK(c, list)
}

// ListByCursor GET /api/v1/user/todos/cursor
func (h *UserTodoHandler) ListByCursor(c *gin.Context) {
	userID, ok := mustUserID(c)
	if !ok {
		return
	}
	token, limit, ok := pagination.ParseCursorQuery(c)
	if !ok {
		resp.Fail(c, errcode.ErrBadRequest)
		return
	}
	page, err := h.svc.ListByCursor(c.Request.Context(), userID, token, limit)
	if err != nil {
		failDomain(c, err)
		return
	}
	resp.OK(c, page)
}

// Create POST /api/v1/user/todos
func (h *UserTodoHandler) Create(c *gin.Context) {
	userID, ok := mustUserID(c)
	if !ok {
		return
	}

	var req createTodoReq
	if !request.Bind(c, &req) {
		return
	}

	item, e := h.svc.Create(c.Request.Context(), userID, &todoservice.CreateInput{
		Title: req.Title,
	})
	if e != nil {
		failDomain(c, e)
		return
	}
	resp.OK(c, item)
}

// Get GET /api/v1/user/todos/:id
func (h *UserTodoHandler) Get(c *gin.Context) {
	userID, ok := mustUserID(c)
	if !ok {
		return
	}

	var param todoIDParam
	if !request.BindURI(c, &param) {
		return
	}

	item, e := h.svc.Get(c.Request.Context(), userID, param.ID)
	if e != nil {
		failDomain(c, e)
		return
	}
	resp.OK(c, item)
}

// Update PATCH /api/v1/user/todos/:id
func (h *UserTodoHandler) Update(c *gin.Context) {
	userID, ok := mustUserID(c)
	if !ok {
		return
	}

	var param todoIDParam
	if !request.BindURI(c, &param) {
		return
	}

	var req updateTodoReq
	if !request.Bind(c, &req) {
		return
	}
	// 没有任何字段的 PATCH 没有可更新的内容：在边界直接拒绝，
	// 避免一次无意义的写库（service 层保留同样的校验兜底）。
	if req.Title == nil && req.Done == nil {
		resp.Fail(c, errcode.ErrValidation)
		return
	}

	item, e := h.svc.Update(c.Request.Context(), userID, param.ID, &todoservice.UpdateInput{
		Title: req.Title,
		Done:  req.Done,
	})
	if e != nil {
		failDomain(c, e)
		return
	}
	resp.OK(c, item)
}

// Delete DELETE /api/v1/user/todos/:id
func (h *UserTodoHandler) Delete(c *gin.Context) {
	userID, ok := mustUserID(c)
	if !ok {
		return
	}

	var param todoIDParam
	if !request.BindURI(c, &param) {
		return
	}

	if e := h.svc.Delete(c.Request.Context(), userID, param.ID); e != nil {
		failDomain(c, e)
		return
	}
	resp.OK(c, nil)
}
