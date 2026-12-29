package nacos

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
)

func TestSchemaInitSharedAcrossTargets(t *testing.T) {
	for _, want := range []error{nil, errors.New("import failed")} {
		var init schemaInit
		var calls atomic.Int32
		var wg sync.WaitGroup
		for range 12 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				got := init.run(func() error { calls.Add(1); return want })
				if got != want {
					t.Errorf("got %v, want %v", got, want)
				}
			}()
		}
		wg.Wait()
		if calls.Load() != 1 {
			t.Fatalf("schema executed %d times", calls.Load())
		}
	}
}

func TestDatabaseInitializationDefaults(t *testing.T) {
	for _, tc := range []struct {
		params map[string]any
		want   bool
	}{
		{map[string]any{"dbSource": "manual"}, true},
		{map[string]any{"dbSource": "existing", "initDatabase": false}, false},
		{map[string]any{"dbSource": "local", "initDatabase": true}, false},
	} {
		if got := nacosOptions(tc.params, "standalone").Database.Init; got != tc.want {
			t.Errorf("%v: init=%v", tc.params, got)
		}
	}
}
