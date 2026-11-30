package web

import (
	"testing"

	"steki-bot/internal/discord"

	"steki-bot/internal/bot"
)

func TestMayUpload(t *testing.T) {
	member := func(roles ...string) *discord.Member { return &discord.Member{Roles: roles} }
	for name, tc := range map[string]struct {
		m    *discord.Member
		want bool
	}{
		"verified member":  {member(bot.HMURoleID), true},
		"verified outside": {member(bot.OutsiderRoleID), true},
		"moderator":        {member(bot.ModRoleID), true},
		"staff":            {member(bot.StaffRoleID), true},
		"no roles":         {member(), false},
		"other role only":  {member("1234"), false},
		"no member":        {nil, false},
	} {
		if got := mayUpload(tc.m); got != tc.want {
			t.Errorf("%s: mayUpload = %v, want %v", name, got, tc.want)
		}
	}
}
