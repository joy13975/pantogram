.PHONY: install test test-pi lint check proxy

proxy:
	cd proxy && go build -buildvcs=false -o ../local/pantogram .

install: proxy
	python3 install.py

test: proxy
	cd proxy && go test -race -failfast ./...
	python3 -m unittest discover -s tests -v -f
	node --test tests/*.test.mjs

test-pi:
	node --test tests/pi-runtime.test.mjs

lint:
	uvx --offline ruff check bin/pantogram-claude bin/pantogram-quota bin/pantogram-stats bin/opencode-resume bin/pantogram auth_watch.py install.py proxy_runtime.py quota_tui.py requesty_budget.py tests

check: lint test
