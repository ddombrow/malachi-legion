port := "7070"

# Build bin/legion.
build:
    go build -o bin/legion ./cmd/legion

# Run the UI on localhost only.
serve: build
    bin/legion serve -addr 127.0.0.1:{{port}}

# Run the UI and share it with the tailnet over HTTPS (tailnet only, no login).
tailnet: build
    tailscale serve --bg {{port}}
    bin/legion serve -addr 127.0.0.1:{{port}}

# Stop sharing the UI with the tailnet.
untailnet:
    tailscale serve --https=443 off

# What AGENTS.md asks for before committing.
check:
    go vet ./... && go test ./...
