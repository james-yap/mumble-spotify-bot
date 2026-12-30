name := mumble-spotify-bot
bin := $(HOME)/.local/bin/$(name)
unit := $(HOME)/.config/systemd/user/$(name).service

.PHONY: install test
install:
	go build -tags nolibopusfile -trimpath -o "$(bin)" .
	install -Dm644 $(name).service "$(unit)"
	systemctl --user daemon-reload

test:
	go test -tags nolibopusfile ./...
