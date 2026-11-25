package main

import (
	"github.com/gin-gonic/gin"
)

// listTasks 返回全部任务（讲解注释，剥离器应忽略）
func listTasks(c *gin.Context) {
	c.JSON(200, gin.H{"tasks": []string{}})
}

func main() {
	r := gin.Default()
	r.GET("/api/v1/tasks", listTasks)
	_ = r.Run(":9090")
}
