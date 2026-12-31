package service

import (
	basicDao "github.com/linyu-im/linyu-server/linyu-basic-service/internal/dao"
	basicModel "github.com/linyu-im/linyu-server/linyu-basic-service/pkg/model"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/constant"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/db"
)

var NoticeService = newNoticeService()

func newNoticeService() *noticeService {
	return &noticeService{}
}

type noticeService struct{}

func (s *noticeService) GroupList(userId string) ([]*basicModel.Notice, error) {
	return s.GroupNotices(userId, true)
}

func (s *noticeService) GroupNotices(userId string, markRead bool) ([]*basicModel.Notice, error) {
	list, err := basicDao.NoticeDao.ListByUserIdAndType(db.RDB, userId, constant.NoticeType.Group)
	if err != nil || !markRead {
		return list, err
	}
	var last string
	for _, item := range list {
		last = newerBadgeID(last, item.ID)
	}
	return list, markGroupBadgeRead(userId, constant.BadgeCode.GroupNotion, last)
}
