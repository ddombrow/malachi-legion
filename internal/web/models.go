package web

import (
	"context"
	"os"
	"sort"
	"sync"
	"time"

	"github.com/ddombrow/malachi/coding"
)

// providerModels lists every model the user's providers serve, as malachi
// describes them: providers whose API key is set, and keyless ones (a local
// Ollama) whose list could be read. malachi caches each list for an hour,
// so only the first page after that waits for them. Tests replace it.
var providerModels = func(ctx context.Context) []coding.ModelDetails {
	settings, err := coding.LoadSettings(coding.Home())
	if err != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var (
		mu  sync.Mutex
		wg  sync.WaitGroup
		out []coding.ModelDetails
	)
	for _, pc := range settings.ProviderConfigs() {
		if pc.APIKeyEnv != "" && os.Getenv(pc.APIKeyEnv) == "" {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			ds, err := pc.ListModels(ctx)
			if err != nil && pc.APIKeyEnv == "" {
				return // keyless and unreachable: nothing runs there
			}
			mu.Lock()
			out = append(out, ds...)
			mu.Unlock()
		}()
	}
	wg.Wait()
	return out
}

// modelRefs are the "provider/model" references of the models of type
// typ, plus extra (the models legion's configuration names), sorted and
// each once.
func modelRefs(ds []coding.ModelDetails, typ string, extra ...string) []string {
	seen := map[string]bool{}
	var out []string
	add := func(ref string) {
		if ref != "" && !seen[ref] {
			seen[ref] = true
			out = append(out, ref)
		}
	}
	for _, d := range ds {
		if d.Type == typ {
			add(d.Provider + "/" + d.Model)
		}
	}
	for _, e := range extra {
		add(e)
	}
	sort.Strings(out)
	return out
}
