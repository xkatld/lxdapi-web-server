package user

import (
	"strconv"

	"github.com/gin-gonic/gin"
	"lxdapi/internal/db"
	"lxdapi/models"
	"lxdapi/pkg/response"
)

func GetTask(c *gin.Context) {
	task_id, err := strconv.ParseUint(c.Param("id"), 10, 64)
	identity, _ := c.Get("username")
	username, _ := identity.(string)
	var task models.Task
	if err != nil || task_id == 0 || username == "" ||
		db.DB.Where("id = ? AND user_id = ?", task_id, username).First(&task).Error != nil || task.UserID != username {
		response.Error(c, 404, "任务不存在")
		return
	}

	response.Success(c, gin.H{
		"id":        task.ID,
		"status":    task.Status,
		"action":    task.Action,
		"error_msg": task.ErrorMsg,
	})
}
