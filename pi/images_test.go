package pi

import (
	"slices"
	"strings"
	"testing"

	"github.com/ouroboric-dev/gungnir"
	"github.com/ouroboric-dev/gungnir/agent"
)

func imagesAgent(t *testing.T) *Agent {
	t.Helper()
	place := own
	place.Images = true
	return agentAt(t, place, agent.Env{})
}

func TestImagesAreAtArguments(t *testing.T) {
	imgs := []string{"shots/b.png", "a.png", "shots/c.png"}
	_, argv, _, err := command(t, imagesAgent(t), func(tk *gungnir.Task) { tk.Images = imgs })
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"@shots/b.png", "@a.png", "@shots/c.png"}
	if n := len(argv); n < 3 || !slices.Equal(argv[n-3:], want) {
		t.Errorf("argv = %v, want it to end with %v", argv, want)
	}
	if i := slices.Index(argv, "--tools"); i < 0 || i+2 >= len(argv) {
		t.Errorf("the flags do not come first: %v", argv)
	}
	_, argv, _, err = command(t, imagesAgent(t), func(tk *gungnir.Task) { tk.Images, tk.Output = imgs, `{}` })
	if err != nil {
		t.Fatal(err)
	}
	if n := len(argv); !slices.Equal(argv[n-3:], want) || flagValue(argv, "-e") != bridge {
		t.Errorf("with an output: %v", argv)
	}
	_, argv, _, _ = command(t, imagesAgent(t), nil)
	if slices.ContainsFunc(argv, func(s string) bool { return strings.HasPrefix(s, "@") }) {
		t.Errorf("a task without images has an @ argument: %v", argv)
	}
}

func TestImagesAreRefusedAtAPlaceThatReadsNone(t *testing.T) {
	for _, place := range []agent.Place{own, atOpenRouter} {
		_, _, _, err := command(t, agentAt(t, place, agent.Env{}), func(tk *gungnir.Task) { tk.Model, tk.Images = place.Model, []string{"a.png"} })
		want := "pi: the task has images and the model " + place.Model + " does not read images there: set images: true on the endpoint's model, or choose one that does"
		if err == nil || err.Error() != want {
			t.Errorf("%s: error = %v, want %q", place.Kind, err, want)
		}
	}
}

func TestTaskImagesAreChecked(t *testing.T) {
	for _, bad := range [][]string{{"/abs/a.png"}, {"../a.png"}, {"a.jpg"}, {"a.png", "a.png"}, {"./a.png"}} {
		_, _, _, err := command(t, imagesAgent(t), func(tk *gungnir.Task) { tk.Images = bad })
		if err == nil || !strings.HasPrefix(err.Error(), "pi: image ") {
			t.Errorf("images %v: error = %v, want pi: image ...", bad, err)
		}
	}
}

func TestImageInputIsListedOnlyWhereThePlaceReadsImages(t *testing.T) {
	for _, place := range []agent.Place{own, atOpenRouter} {
		for images, want := range map[bool][]string{false: {"text"}, true: {"text", "image"}} {
			place.Images = images
			if got := sessionAt(t, place, "").model.Input; !slices.Equal(got, want) {
				t.Errorf("%s, images %v: input = %v, want %v", place.Kind, images, got, want)
			}
		}
	}
}
