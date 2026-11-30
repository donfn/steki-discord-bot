package web

import (
	"testing"

	"steki-bot/internal/discord"
)

func TestIsOldMCPAnnouncement(t *testing.T) {
	bot := &discord.User{ID: "bot"}
	embeds, current := mcpAnnouncementCard()
	old := []discord.MessageComponent{&discord.ActionsRow{Components: []discord.MessageComponent{
		&discord.Button{Label: "Οδηγίες σύνδεσης", Style: discord.LinkButton, URL: "https://x/mcp/setup?t=a"},
	}}}
	now := []discord.MessageComponent{&discord.ActionsRow{Components: []discord.MessageComponent{
		&discord.Button{Label: "Οδηγίες σύνδεσης", Style: discord.PrimaryButton, CustomID: mcpGuideButtonID},
	}}}
	if len(current) != 1 || embeds[0].Title != mcpAnnouncementTitle {
		t.Fatal("unexpected card")
	}
	for name, tc := range map[string]struct {
		m    *discord.Message
		want bool
	}{
		"old":          {&discord.Message{Author: bot, Embeds: embeds, Components: old}, true},
		"current":      {&discord.Message{Author: bot, Embeds: embeds, Components: now}, false},
		"someone else": {&discord.Message{Author: &discord.User{ID: "u"}, Embeds: embeds, Components: old}, false},
		"other embed":  {&discord.Message{Author: bot, Embeds: []*discord.MessageEmbed{{Title: "x"}}, Components: old}, false},
	} {
		if got := isOldMCPAnnouncement(tc.m, "bot"); got != tc.want {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}
}
