package http

import (
	adminservice "backend/internal/service/admin"
	"backend/pkg/errcode"
	"backend/pkg/pagination"
	"backend/pkg/request"
	"backend/pkg/resp"

	"github.com/gin-gonic/gin"
)

type AdminUserHandler struct {
	svc adminservice.Service
}

// NewAdminUserHandler 构造后台用户管理 handler；路由在 AdminModule 中注册。
func NewAdminUserHandler(svc adminservice.Service) *AdminUserHandler {
	return &AdminUserHandler{svc: svc}
}

type adminUserIDParam struct {
	ID string `uri:"id" binding:"required,uuid"`
}

type updateRoleReq struct {
	Role string `json:"role" binding:"required,oneof=admin user"`
}

type setStatusReq struct {
	Status string `json:"status" binding:"required,oneof=active disabled"`
}

// List GET /api/v1/admin/users?page=&page_size=&keyword=&status=
func (h *AdminUserHandler) List(c *gin.Context) {
	page := pagination.ParseQuery(c)
	in := adminservice.ListInput{
		Keyword: c.Query("keyword"),
		Status:  c.Query("status"),
	}

	list, e := h.svc.ListUsers(c.Request.Context(), in, page)
	if e != nil {
		failDomain(c, e)
		return
	}
	resp.OK(c, list)
}

// ListByCursor GET /api/v1/admin/users/cursor。独立于需要 total 的页码列表。
func (h *AdminUserHandler) ListByCursor(c *gin.Context) {
	if _, exists := c.GetQuery("page"); exists {
		resp.Fail(c, errcode.ErrBadRequest)
		return
	}
	in := adminservice.ListInput{Keyword: c.Query("keyword"), Status: c.Query("status")}
	list, err := h.svc.ListUsersByCursor(c.Request.Context(), in, c.Query("cursor"), pagination.ParseQuery(c).PageSize)
	if err != nil {
		failDomain(c, err)
		return
	}
	resp.OK(c, list)
}

// Get GET /api/v1/admin/users/:id
func (h *AdminUserHandler) Get(c *gin.Context) {
	var param adminUserIDParam
	if !request.BindURI(c, &param) {
		return
	}

	item, e := h.svc.GetUser(c.Request.Context(), param.ID)
	if e != nil {
		failDomain(c, e)
		return
	}
	resp.OK(c, item)
}

// UpdateRole PATCH /api/v1/admin/users/:id/role
func (h *AdminUserHandler) UpdateRole(c *gin.Context) {
	actingUserID, ok := mustUserID(c)
	if !ok {
		return
	}

	var param adminUserIDParam
	if !request.BindURI(c, &param) {
		return
	}

	var req updateRoleReq
	if !request.Bind(c, &req) {
		return
	}

	item, e := h.svc.UpdateRole(c.Request.Context(), actingUserID, param.ID, req.Role)
	if e != nil {
		failDomain(c, e)
		return
	}
	resp.OK(c, item)
}

// SetStatus PATCH /api/v1/admin/users/:id/status
func (h *AdminUserHandler) SetStatus(c *gin.Context) {
	actingUserID, ok := mustUserID(c)
	if !ok {
		return
	}

	var param adminUserIDParam
	if !request.BindURI(c, &param) {
		return
	}

	var req setStatusReq
	if !request.Bind(c, &req) {
		return
	}

	item, e := h.svc.SetStatus(c.Request.Context(), actingUserID, param.ID, req.Status)
	if e != nil {
		failDomain(c, e)
		return
	}
	resp.OK(c, item)
}
