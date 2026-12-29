package services

import (
	"context"
	"fmt"
	"strconv"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
)

// expected is the image that Docker should have for the live service, by the notes. "" is not known.
func (s *situation) expected() string {
	switch label := generation(s.live); {
	case label == 0 || label > s.note.Generation:
		return ""
	case label == s.note.Generation:
		return s.note.Image
	}
	return s.note.ImageBefore // the last one was rolled back
}

func dockerHas(has, should string) string {
	return fmt.Sprintf("Docker has the image %s, and it should be %s", has, should)
}

// otherImage says that somebody else has given the service another image than this agent did. Without a note of it, the definition says what it should be: when that was a good one, as else an
// earlier version runs, and when its image has not the same content under another name, as then the tasks were kept.
func (l *Loop) otherImage(ctx context.Context, s *situation) string {
	w := s.want
	if s.live == nil {
		return ""
	}
	const by = ". Somebody else has changed it. The next definition puts that right"
	should := s.expected()
	if should != "" {
		if s.live.Image == should {
			return ""
		}
		return clip(dockerHas(s.live.Image, should) + by)
	}
	if w.Definition == nil || !w.Recreate || generation(s.live) != w.Generation || s.live.Image == w.Definition.Image {
		return ""
	}
	now, err := l.docker.Image(ctx, s.live.Image)
	if err == nil && now.ContentKey != "" {
		if its, err := l.docker.Image(ctx, w.Definition.Image); err == nil && its.ContentKey == now.ContentKey {
			return ""
		}
	}
	return clip(dockerHas(s.live.Image, w.Definition.Image) + ", by its definition")
}

// portsInTheWay says that an update cannot work: with start-first the new task needs a port of the machine that the old one still has, on every node where it could run. Swarm waits then,
// until the time is over, while the old task serves.
func portsInTheWay(s *situation, node string) string {
	d := s.want.Definition
	if d.Update.Order != engine.StartFirst || s.want.Replicas == nil || *s.want.Replicas < 1 {
		return ""
	}
	port := 0
	for _, p := range d.Ports {
		if p.Mode == "host" && p.Published != 0 {
			port = p.Published
			break
		}
	}
	if port == 0 {
		return ""
	}
	fitting := 0
	for _, n := range s.facts.nodes {
		if n.State == "ready" && n.Availability == "active" && (node == "" || n.ID == node) {
			fitting++
		}
	}
	if fitting > *s.want.Replicas {
		return ""
	}
	where := "the " + strconv.Itoa(fitting) + " nodes where it can run are"
	if fitting <= 1 {
		where = "the one node where it can run is"
	}
	return fmt.Sprintf("the port %d of the machine and start-first do not go together, as %s taken by the tasks of before: each update that replaces a task waits until its time is over. "+
		"Use stop-first, or the mode ingress", port, where)
}
