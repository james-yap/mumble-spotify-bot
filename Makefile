name := mumble-spotify-bot
bin := $(HOME)/.local/bin/$(name)
soloist_bin := $(HOME)/.local/bin/soloist
unit := $(HOME)/.config/systemd/user/$(name).service

.PHONY: install install-soloist test
install:
	go build -tags nolibopusfile -trimpath -o "$(bin)" .
	install -Dm644 $(name).service "$(unit)"
	systemctl --user daemon-reload

install-soloist:
	@arch=$$(uname -m); \
	case "$$arch" in \
		x86_64) pkg=x86_64 ;; \
		aarch64) pkg=arm64 ;; \
		armv7l) pkg=arm32 ;; \
		*) echo "Unsupported architecture: $$arch" >&2; exit 1 ;; \
	esac; \
	tmp=$$(mktemp -d); \
	trap 'rm -rf "$$tmp"' EXIT; \
	curl --fail --location -o "$$tmp/soloist.tar.gz" "https://soloist-builds.spotifycdn.com/soloist_release_$$pkg.tar.gz"; \
	tar -xzf "$$tmp/soloist.tar.gz" -C "$$tmp" soloist; \
	"$$tmp/soloist" --version; \
	install -Dm755 "$$tmp/soloist" "$(soloist_bin)"

test:
	go test -tags nolibopusfile ./...
