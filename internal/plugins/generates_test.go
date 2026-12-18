package plugins

import (
	"slices"
	"testing"

	"github.com/sideways-works/pipelinegen/internal/deps"
	"github.com/sideways-works/pipelinegen/plugin"
)

func TestGeneratesLinksStayOutOfLinksAndOnesToNothingAreDropped(t *testing.T) {
	tr := &deps.Tree{Units: map[string]deps.Unit{"go:a#func:Seed": {}, "pg:data:public.notes": {}}, CannotTell: map[string]string{}}
	uses := plugin.Link{From: "go:a#func:Seed", To: "pg:data:public.notes", Kind: plugin.LinkUses}
	held := plugin.Link{From: "pg:data:public.notes", To: "go:a#func:Seed", Kind: plugin.LinkGenerates}
	dangling := plugin.Link{From: "pg:data:public.notes", To: "go:a#func:Gone", Kind: plugin.LinkGenerates}

	unread := plugin.Link{From: plugin.GeneratesUnread, To: "go:a#func:Seed", Kind: plugin.LinkGenerates}

	rest, gen := splitGenerates(tr, []plugin.Link{uses, held, dangling, unread})

	if !slices.Equal(rest, []plugin.Link{uses}) || !slices.Equal(gen, []plugin.Link{held}) {
		t.Errorf("links %v, generates %v", rest, gen)
	}

	if !slices.Equal(tr.GeneratesDropped, []plugin.Link{dangling}) || !slices.Equal(tr.UnreadWrites, []string{"go:a#func:Seed"}) {
		t.Errorf("dropped %v, unread writes %v", tr.GeneratesDropped, tr.UnreadWrites)
	}

	if len(tr.CannotTell) != 0 {
		t.Errorf("a generates link to nothing made %v can't tell", tr.CannotTell)
	}
}
