## Instructions 
- Use skills whenever you can rather then doing it all by youself
- dont fall in loop to fix a issue, stop and let me know

## Skills
Before starting a task, load the matching skill with the skill tool:

- `large-codebase`: finding code, what uses it, changes in existing projects
- `golang`: any Go code, go.mod, compile errors
- `fix-errors`: failed commands, repeated errors, failing tests
- `solidity`: smart contracts, contract tests, security checks
- `frontend-dapp`: websites, UI, wallet connection
- `backend-api`: APIs, databases, login, background jobs
- `captcha-bypass-methodology`: CAPTCHA recognition, image/click/slider challenges, CAPTCHA verification, and authorized CAPTCHA security testing
- `web-scraping`: getting data from websites, crawling
- `solidity-testing`: deeper contract tests, coverage, gas
- `solidity-security`: security review, before any deployment
- `html-parsing`: tables, prices, dates, messy HTML
- `dynamic-pages`: scrolling, buttons, logged-in pages
- `docker-deploy`: Docker, nginx, HTTPS, deployment
- `ubuntu-server`: SSH, server setup, firewall, server problems

## Running commands
- Before using a library, check the real names in the installed version: `go doc PACKAGE.NAME`. Never guess them.
- After editing Go code, run `go build ./... && go vet ./...` before `go run`.
- `grep` exit code 1 means "no match", not an error. End search commands with `|| true`. Never add it to builds or tests.
- Run one check per command, not long chains with `;`.
- Read a file before overwriting it. Check that a path exists before opening it.
- If the same command or site fails twice, stop and tell me the error and the likely cause.

## Safety
- Never put private keys, seed phrases or passwords in code.
- Keep secrets in `.env`, and make sure `.env` is in `.gitignore`.
- Ask me before deleting files or installing new packages.

