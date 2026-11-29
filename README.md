# hackagent — Хак-контест ФКН × Авито

Агент, который автоматически находит контртесты к неправильным решениям
олимпиадных задач. Для каждой пары «условие + неверное решение» он строит
один вход, на котором это решение даёт WA, RE, ML или TL, а авторское
решение отрабатывает корректно. Код — Go без внешних зависимостей, модель —
`Qwen/Qwen3-Coder-Next` через API контеста.

## Запуск

Пошаговая инструкция по установке, настройке и запуску лежит в skill
[`.agents/skills/hackagent-setup/SKILL.md`](.agents/skills/hackagent-setup/SKILL.md).
Её можно читать как человек, а можно открыть любого AI-агента (Claude Code,
Codex, pi и т.п.) в корне репозитория и попросить «выполни skill
`hackagent-setup`» — он проведёт настройку и прогон сам.

Коротко:

```bash
cd agent
cp .env.example .env.local              # вписать ключ команды и путь к python3.12
echo -n '<hc_session>' > .hack_cookie   # cookie кабинета, нужна только для fetch
go build ./... && go run ./cmd/hackagent fetch
go run ./cmd/hackagent run -tasks 1 -workers 2
go run ./cmd/hackagent report
```

## Документация

- [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md) — устройство пайплайна
- [docs/EXPERIMENTS.md](docs/EXPERIMENTS.md) — флаги, абляции, измерения
- [docs/REPORT-2026-11-29-deepseek-eval.md](docs/REPORT-2026-11-29-deepseek-eval.md) — полный прогон на 50 парах
- [docs/TODO.md](docs/TODO.md) — известные ограничения
- [docs/contest/](docs/contest/) — условия и правила контеста
