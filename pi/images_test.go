package pi

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/ouroboric-dev/gungnir"
)

func imagesLocal(t *testing.T) *Agent {
	t.Helper()
	cfg := localConfig()
	cfg.Images = true
	a, err := New(localModel, cfg)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestImagesAreAtArguments(t *testing.T) {
	imgs := []string{"shots/b.png", "a.png", "shots/c.png"}
	_, argv, _, err := command(t, imagesLocal(t), func(tk *gungnir.Task) { tk.Images = imgs })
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
	_, argv, _, err = command(t, imagesLocal(t), func(tk *gungnir.Task) { tk.Images, tk.Output = imgs, `{}` })
	if err != nil {
		t.Fatal(err)
	}
	if n := len(argv); !slices.Equal(argv[n-3:], want) || flagValue(argv, "-e") != bridge {
		t.Errorf("with an output: %v", argv)
	}
	_, argv, _, _ = command(t, imagesLocal(t), nil)
	if slices.ContainsFunc(argv, func(s string) bool { return strings.HasPrefix(s, "@") }) {
		t.Errorf("a task without images has an @ argument: %v", argv)
	}
}

func TestImagesRefusedWithoutTheRoleFlag(t *testing.T) {
	for name, a := range map[string]*Agent{"local": localAgent(t), "openrouter": orAgent(t, orConfig())} {
		model := localModel
		if name == "openrouter" {
			model = orModel
		}
		_, _, _, err := command(t, a, func(tk *gungnir.Task) { tk.Model, tk.Images = model, []string{"a.png"} })
		want := "pi: the task has images and the role's model " + model + " does not read images: set images: true on the role, or choose a model that does"
		if err == nil || err.Error() != want {
			t.Errorf("%s: error = %v, want %q", name, err, want)
		}
	}
}

func TestTaskImagesAreChecked(t *testing.T) {
	for _, bad := range [][]string{{"/abs/a.png"}, {"../a.png"}, {"a.jpg"}, {"a.png", "a.png"}, {"./a.png"}} {
		_, _, _, err := command(t, imagesLocal(t), func(tk *gungnir.Task) { tk.Images = bad })
		if err == nil || !strings.HasPrefix(err.Error(), "pi: image ") {
			t.Errorf("images %v: error = %v, want pi: image ...", bad, err)
		}
	}
}

type imgModels struct {
	Providers map[string]struct {
		Models         []struct{ Input []string }
		ModelOverrides map[string]struct {
			Input []string
			Cost  map[string]float64
		}
		Compat map[string]json.RawMessage
	}
}

func parseModels(t *testing.T, text string) imgModels {
	t.Helper()
	var f imgModels
	if err := json.Unmarshal([]byte(text), &f); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestImageInputIsListedOnlyWhenTheRoleSaysSo(t *testing.T) {
	// A local model: the models[] entry.
	for _, images := range []bool{false, true} {
		cfg := localConfig()
		cfg.Images = images
		a, err := New(localModel, cfg)
		if err != nil {
			t.Fatal(err)
		}
		text, err := a.modelsJSON()
		if err != nil {
			t.Fatal(err)
		}
		want := []string{"text"}
		if images {
			want = []string{"text", "image"}
		}
		if got := parseModels(t, text).Providers["local"].Models[0].Input; !slices.Equal(got, want) {
			t.Errorf("local, images %v: input = %v, want %v", images, got, want)
		}
	}
	// OpenRouter: the modelOverrides entry, made even without a price or privacy; never a models entry.
	for _, c := range []struct {
		name   string
		mod    func(*Config)
		want   string
		inOver bool
	}{
		{"no images", func(c *Config) {}, `{"providers":{}}`, false},
		{"images only", func(c *Config) { c.Images = true }, `{"providers":{"openrouter":{"modelOverrides":{"openai/gpt-4o-mini":{"input":["text","image"]}}}}}`, true},
		{"images and a price", func(c *Config) { c.Images, c.Price = true, &Price{Input: 1, Output: 2} },
			`{"providers":{"openrouter":{"modelOverrides":{"openai/gpt-4o-mini":{"cost":{"input":1,"output":2,"cacheRead":0,"cacheWrite":0},"input":["text","image"]}}}}}`, true},
		{"images and strict", func(c *Config) { c.Images, c.Privacy = true, "strict" },
			`{"providers":{"openrouter":{"compat":{"openRouterRouting":{"data_collection":"deny","zdr":true,"allow_fallbacks":false}},"modelOverrides":{"openai/gpt-4o-mini":{"input":["text","image"]}}}}}`, true},
	} {
		cfg := orConfig()
		c.mod(&cfg)
		text, err := orAgent(t, cfg).modelsJSON()
		if err != nil {
			t.Fatal(err)
		}
		if text != c.want {
			t.Errorf("%s: models.json =\n%s\nwant\n%s", c.name, text, c.want)
		}
		if strings.Contains(text, `"models"`) {
			t.Errorf("%s: a models entry would reset the catalogue's limits: %s", c.name, text)
		}
	}
}
