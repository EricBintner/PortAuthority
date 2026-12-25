package runner

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func writePackageJSON(t *testing.T, dir, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(content), 0o644); err != nil {
		t.Fatalf("write package.json: %v", err)
	}
}

func TestBuildLaunchArgsDirectAndNPX(t *testing.T) {
	dir := t.TempDir()

	cases := []struct {
		name     string
		cmdArgs  []string
		slotPort int
		wantArgs []string
		wantEnv  []string
		wantFW   string
	}{
		{
			name:     "direct vite",
			cmdArgs:  []string{"vite"},
			slotPort: 4100,
			wantArgs: []string{"vite", "--port", "4100", "--strictPort"},
			wantFW:   "vite",
		},
		{
			name:     "npx vite",
			cmdArgs:  []string{"npx", "vite"},
			slotPort: 4110,
			wantArgs: []string{"npx", "vite", "--port", "4110", "--strictPort"},
			wantFW:   "vite",
		},
		{
			name:     "node_modules bin vite",
			cmdArgs:  []string{"./node_modules/.bin/vite", "--host"},
			slotPort: 4120,
			wantArgs: []string{"./node_modules/.bin/vite", "--host", "--port", "4120", "--strictPort"},
			wantFW:   "vite",
		},
		{
			name:     "astro direct",
			cmdArgs:  []string{"astro", "dev"},
			slotPort: 4100,
			wantArgs: []string{"astro", "dev", "--port", "4100"},
			wantFW:   "astro",
		},
		{
			name:     "nuxt direct",
			cmdArgs:  []string{"npx", "nuxt", "dev"},
			slotPort: 4100,
			wantArgs: []string{"npx", "nuxt", "dev", "--port", "4100"},
			wantFW:   "nuxt",
		},
		{
			name:     "next relies on PORT env",
			cmdArgs:  []string{"next", "dev"},
			slotPort: 4100,
			wantArgs: []string{"next", "dev"},
			wantFW:   "next",
		},
		{
			name:     "uvicorn direct",
			cmdArgs:  []string{"uvicorn", "app.main:app", "--reload"},
			slotPort: 4101,
			wantArgs: []string{"uvicorn", "app.main:app", "--reload", "--port", "4101"},
			wantFW:   "uvicorn",
		},
		{
			name:     "python -m uvicorn",
			cmdArgs:  []string{"python3", "-m", "uvicorn", "main:app"},
			slotPort: 4101,
			wantArgs: []string{"python3", "-m", "uvicorn", "main:app", "--port", "4101"},
			wantFW:   "uvicorn",
		},
		{
			name:     "fastapi dev",
			cmdArgs:  []string{"fastapi", "dev", "main.py"},
			slotPort: 4101,
			wantArgs: []string{"fastapi", "dev", "main.py", "--port", "4101"},
			wantFW:   "fastapi",
		},
		{
			name:     "flask sets FLASK_RUN_PORT",
			cmdArgs:  []string{"flask", "run"},
			slotPort: 4102,
			wantArgs: []string{"flask", "run"},
			wantEnv:  []string{"FLASK_RUN_PORT=4102"},
			wantFW:   "flask",
		},
		{
			name:     "python -m flask",
			cmdArgs:  []string{"python", "-m", "flask", "run"},
			slotPort: 4102,
			wantArgs: []string{"python", "-m", "flask", "run"},
			wantEnv:  []string{"FLASK_RUN_PORT=4102"},
			wantFW:   "flask",
		},
		{
			name:     "unknown command unchanged",
			cmdArgs:  []string{"go", "run", "./cmd/api"},
			slotPort: 4100,
			wantArgs: []string{"go", "run", "./cmd/api"},
			wantFW:   "",
		},
		{
			name:     "empty args",
			cmdArgs:  nil,
			slotPort: 4100,
			wantArgs: nil,
			wantFW:   "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			origCopy := append([]string(nil), tc.cmdArgs...)
			gotArgs, gotEnv, gotFW := BuildLaunchArgs(dir, tc.slotPort, tc.cmdArgs)
			if gotFW != tc.wantFW {
				t.Errorf("framework = %q, want %q", gotFW, tc.wantFW)
			}
			if !reflect.DeepEqual(gotArgs, tc.wantArgs) {
				t.Errorf("finalArgs = %v, want %v", gotArgs, tc.wantArgs)
			}
			if !reflect.DeepEqual(gotEnv, tc.wantEnv) {
				t.Errorf("extraEnv = %v, want %v", gotEnv, tc.wantEnv)
			}
			// Must not mutate input slice.
			if !reflect.DeepEqual(tc.cmdArgs, origCopy) {
				t.Errorf("input cmdArgs mutated: %v -> %v", origCopy, tc.cmdArgs)
			}
		})
	}
}

func TestBuildLaunchArgsPackageJSONScripts(t *testing.T) {
	viteDir := t.TempDir()
	writePackageJSON(t, viteDir, `{
		"scripts": {
			"dev": "vite",
			"preview": "vite preview",
			"test": "vitest"
		}
	}`)

	astroDir := t.TempDir()
	writePackageJSON(t, astroDir, `{"scripts": {"dev": "astro dev"}}`)

	nuxtDir := t.TempDir()
	writePackageJSON(t, nuxtDir, `{"scripts": {"dev": "cross-env NODE_ENV=dev nuxt dev"}}`)

	nextDir := t.TempDir()
	writePackageJSON(t, nextDir, `{"scripts": {"dev": "next dev", "start": "next start"}}`)

	cases := []struct {
		name     string
		dir      string
		cmdArgs  []string
		slotPort int
		wantArgs []string
		wantFW   string
	}{
		{
			name:     "npm run dev (vite) adds --",
			dir:      viteDir,
			cmdArgs:  []string{"npm", "run", "dev"},
			slotPort: 4100,
			wantArgs: []string{"npm", "run", "dev", "--", "--port", "4100", "--strictPort"},
			wantFW:   "vite",
		},
		{
			name:     "npm run dev with existing -- avoids duplicate --",
			dir:      viteDir,
			cmdArgs:  []string{"npm", "run", "dev", "--", "--host"},
			slotPort: 4100,
			wantArgs: []string{"npm", "run", "dev", "--", "--host", "--port", "4100", "--strictPort"},
			wantFW:   "vite",
		},
		{
			name:     "pnpm dev (vite) no --",
			dir:      viteDir,
			cmdArgs:  []string{"pnpm", "dev"},
			slotPort: 4100,
			wantArgs: []string{"pnpm", "dev", "--port", "4100", "--strictPort"},
			wantFW:   "vite",
		},
		{
			name:     "yarn dev (vite) no --",
			dir:      viteDir,
			cmdArgs:  []string{"yarn", "dev"},
			slotPort: 4100,
			wantArgs: []string{"yarn", "dev", "--port", "4100", "--strictPort"},
			wantFW:   "vite",
		},
		{
			name:     "bun run dev (vite) no --",
			dir:      viteDir,
			cmdArgs:  []string{"bun", "run", "dev"},
			slotPort: 4100,
			wantArgs: []string{"bun", "run", "dev", "--port", "4100", "--strictPort"},
			wantFW:   "vite",
		},
		{
			name:     "vitest is not misdetected as vite",
			dir:      viteDir,
			cmdArgs:  []string{"npm", "run", "test"},
			slotPort: 4100,
			wantArgs: []string{"npm", "run", "test"},
			wantFW:   "",
		},
		{
			name:     "npm run dev (astro) adds --",
			dir:      astroDir,
			cmdArgs:  []string{"npm", "run", "dev"},
			slotPort: 4130,
			wantArgs: []string{"npm", "run", "dev", "--", "--port", "4130"},
			wantFW:   "astro",
		},
		{
			name:     "pnpm dev (astro) no --",
			dir:      astroDir,
			cmdArgs:  []string{"pnpm", "dev"},
			slotPort: 4130,
			wantArgs: []string{"pnpm", "dev", "--port", "4130"},
			wantFW:   "astro",
		},
		{
			name:     "npm run dev (nuxt) adds --",
			dir:      nuxtDir,
			cmdArgs:  []string{"npm", "run", "dev"},
			slotPort: 4140,
			wantArgs: []string{"npm", "run", "dev", "--", "--port", "4140"},
			wantFW:   "nuxt",
		},
		{
			name:     "yarn start (next) relies on PORT",
			dir:      nextDir,
			cmdArgs:  []string{"yarn", "start"},
			slotPort: 4150,
			wantArgs: []string{"yarn", "start"},
			wantFW:   "next",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotArgs, gotEnv, gotFW := BuildLaunchArgs(tc.dir, tc.slotPort, tc.cmdArgs)
			if gotFW != tc.wantFW {
				t.Errorf("framework = %q, want %q", gotFW, tc.wantFW)
			}
			if !reflect.DeepEqual(gotArgs, tc.wantArgs) {
				t.Errorf("finalArgs = %v, want %v", gotArgs, tc.wantArgs)
			}
			if len(gotEnv) != 0 {
				t.Errorf("unexpected extraEnv = %v", gotEnv)
			}
		})
	}
}

func TestBuildLaunchArgsAlreadyFlaggedAndMissingPackageJSON(t *testing.T) {
	viteDir := t.TempDir()
	writePackageJSON(t, viteDir, `{"scripts": {"dev": "vite"}}`)

	// Already flagged commands must not duplicate flags.
	already := []struct {
		name    string
		dir     string
		cmdArgs []string
		wantFW  string
	}{
		{"--port flag", viteDir, []string{"vite", "--port", "5173"}, "vite"},
		{"-p flag", viteDir, []string{"vite", "-p", "5173"}, "vite"},
		{"--port= flag", viteDir, []string{"vite", "--port=5173"}, "vite"},
		{"npm run dev -- --port", viteDir, []string{"npm", "run", "dev", "--", "--port", "5173"}, "vite"},
		{"uvicorn --port=", viteDir, []string{"uvicorn", "main:app", "--port=8000"}, "uvicorn"},
		{"flask -p", viteDir, []string{"flask", "run", "-p", "5001"}, "flask"},
	}

	for _, tc := range already {
		t.Run(tc.name, func(t *testing.T) {
			gotArgs, gotEnv, gotFW := BuildLaunchArgs(tc.dir, 4100, tc.cmdArgs)
			if gotFW != tc.wantFW {
				t.Errorf("framework = %q, want %q", gotFW, tc.wantFW)
			}
			if !reflect.DeepEqual(gotArgs, tc.cmdArgs) {
				t.Errorf("finalArgs = %v, want unchanged %v", gotArgs, tc.cmdArgs)
			}
			if gotEnv != nil {
				t.Errorf("extraEnv = %v, want nil", gotEnv)
			}
		})
	}

	// Missing package.json must return cleanly without error or panic.
	emptyDir := t.TempDir()
	gotArgs, gotEnv, gotFW := BuildLaunchArgs(emptyDir, 4100, []string{"npm", "run", "dev"})
	if gotFW != "" || gotEnv != nil || !reflect.DeepEqual(gotArgs, []string{"npm", "run", "dev"}) {
		t.Errorf("missing package.json: got (%v, %v, %q), want ([npm run dev], nil, \"\")", gotArgs, gotEnv, gotFW)
	}
}
