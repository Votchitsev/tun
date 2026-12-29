# Issue tracker: GitHub

Задачи и спецификации проекта ведутся в GitHub Issues репозитория `Votchitsev/tun`.
Работай через `gh` из корня репозитория. Перед первой записью в сессии проверяй
цель командой `gh repo view --json nameWithOwner`.

## Основные операции

- Создать задачу: `gh issue create --title "..." --body-file <file>`.
- Прочитать задачу: `gh issue view <number> --json number,title,body,labels,comments`.
- Найти задачи: `gh issue list --state open --json number,title,body,labels`.
- Добавить или убрать метку: `gh issue edit <number> --add-label "..."` или `--remove-label "..."`.
- Оставить комментарий: `gh issue comment <number> --body-file <file>`.
- Закрыть: сначала оставить итоговый комментарий, затем `gh issue close <number>`.

Для дочерних задач используй GitHub sub-issues, если они доступны. Для
зависимостей используй GitHub issue dependencies; если они недоступны, пиши
`Blocked by: #<number>` в начале описания. Задача доступна к работе, когда
все блокирующие задачи закрыты.

## Pull requests as a triage surface

PRs as a request surface: no.

## Для инженерных навыков

«Опубликовать в трекере» означает создать GitHub issue. «Получить задачу»
означает прочитать issue по номеру через `gh issue view`.

Для `/wayfinder` карта — отдельная issue с меткой `wayfinder:map`; дочерние
задачи связаны с ней как sub-issues либо ссылкой `Part of #<map>` в описании.
Тип дочерней задачи обозначается меткой `wayfinder:<type>`. Первой берётся
открытая задача без открытых блокеров и исполнителя. Захват задачи:
`gh issue edit <number> --add-assignee @me`. Результат записывается комментарием,
задача закрывается, а краткий вывод со ссылкой добавляется в карту.
