package web

import (
	"hashbooks/internal/model"
	"hashbooks/internal/service"
)

func displayTitle(workTitle string, ed model.Edition) string {
	return service.DisplayTitle(workTitle, ed)
}
