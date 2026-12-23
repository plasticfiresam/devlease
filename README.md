# devlease

**Общий пул iOS-симуляторов и Android-эмуляторов для AI-агентов и разработчиков на одной машине.**

[English](README.en.md) · [Быстрый старт](#быстрый-старт) · [Примеры](examples/README.md) · [Документация](#документация)

[![CI](https://github.com/plasticfiresam/devlease/actions/workflows/ci.yml/badge.svg)](https://github.com/plasticfiresam/devlease/actions/workflows/ci.yml)
[![Python 3.11+](https://img.shields.io/badge/Python-3.11%2B-blue)](pyproject.toml)
[![MIT](https://img.shields.io/badge/license-MIT-green)](LICENSE)

Два агента запускают тесты одновременно. Один переустанавливает приложение на iPhone,
пока другой делает на нём скриншот. Если же каждый агент создаёт свой симулятор,
быстро заканчивается место на диске.

`devlease` выдаёт каждое устройство только одному участнику за раз. Если все подходящие
устройства заняты, следующий запрос ждёт в очереди. Сервер для этого не нужен.

```mermaid
sequenceDiagram
    participant A as Агент A
    participant D as devlease
    participant B as Агент Б
    A->>D: Нужен iPhone на 20 минут
    D-->>A: iPhone свободен, запускаю тесты
    B->>D: Нужен тот же iPhone
    D-->>B: В очереди
    A->>D: Тесты завершены через 3 минуты
    D-->>B: iPhone свободен, можно начинать
```

## Установка

Нужен Python 3.11+ на POSIX-системе. Для iOS нужны macOS и Xcode, для Android — Android SDK.
У самого `devlease` нет сторонних Python-зависимостей.

```sh
uv tool install git+https://github.com/plasticfiresam/devlease
```

<details>
<summary>Установка через pipx</summary>

```sh
pipx install git+https://github.com/plasticfiresam/devlease
```

</details>

## Быстрый старт

**1. Посмотрите, какие устройства уже есть.** Регистрировать их вручную не нужно.

```sh
devlease status
```

`free` означает, что устройство можно арендовать. Для занятого устройства видны номер
аренды, кто его занял и сколько времени осталось.

**2. Запустите приложение.** Если проект требует хук, сначала [проверьте перехват](docs/agents.md#проверка-хука)
отдельным вызовом. Для примеров ниже нужен Flutter. Из корня приложения выберите одну команду.

iOS:

```sh
devlease run --kind ios --profile phone --ttl 20m --boot -- \
  sh -c 'flutter run -d "$DEVLEASE_SERIAL"'
```

Android:

```sh
devlease run --kind android --ttl 20m --boot -- \
  sh -c 'flutter run -d "$DEVLEASE_SERIAL"'
```

`run` арендует устройство, `--boot` включает его, а Flutter получает идентификатор через
`DEVLEASE_SERIAL`. Одинарные кавычки нужны, чтобы переменная раскрылась **после** выдачи аренды.

**3. Проверьте освобождение устройства.** Когда Flutter завершится, `run` освободит и выключит
устройство. Если 20 минут истекут раньше, `run` сам остановит команду. Выполните `devlease status`:
устройство снова будет `free`, если его ещё не занял следующий участник очереди.

> Приложения, аккаунты и данные сохраняются между арендами. Перед проверкой чистой установки
> убедитесь, что на арендованном устройстве нет нужного пакета.

## Повседневные задачи

| Задача | Что использовать |
| --- | --- |
| Выбрать планшет или версию ОС | `--profile tablet`, `--os 27.0` для iOS или `--os 35` для Android |
| Ограничить ожидание в очереди | `--wait 5m` — отдельно от срока аренды `--ttl` |
| Выполнить несколько команд вручную | `devlease acquire --kind android --ttl 15m --boot` |
| Продлить или завершить ручную аренду | `devlease renew 42 --ttl 10m` или `devlease release 42` |
| Запросить отсутствующую модель | [Пример `request-device`](docs/cli.md#новое-устройство) |
| Посмотреть последние запуски | `devlease history --limit 10` |

Вместо `42` подставьте номер из поля `lease` в ответе `acquire`. Для работы с устройством
используйте поле `serial`. Ручная аренда без `--pid` действует до `release` или истечения срока.

## AI-агенты и интеграции

Подключите [навык devlease](skills/devlease/SKILL.md) к агенту. Он объясняет, как выбрать
устройство, дождаться очереди и вернуть аренду. В Claude Code можно дополнительно подключить
хук `PreToolUse` для проверки команд Bash. Эта настройка не распространяется на Codex.

- [Настройка и проверка хука](docs/agents.md)
- [Flutter](examples/flutter/) и [React Native](examples/react-native/) — готовые задачи для Make и mise

## Веб-интерфейс

```sh
devlease serve
```

Откройте [127.0.0.1:7788](http://127.0.0.1:7788). Здесь видны устройства, аренды, очередь,
память и свободное место на диске. Можно одобрить создание устройства или очистить кэши
Xcode, Gradle и других инструментов. На macOS `devlease service install` включает автозапуск.

## Настройки

По умолчанию можно одновременно арендовать два устройства каждой платформы на срок до 30 минут.
Создание девятого симулятора iOS или пятого эмулятора Android требует подтверждения.
Если на диске осталось меньше 20 ГБ, подтверждение нужно для любого нового устройства.

`devlease serve` выключает устройства пула, которые работают больше часа без аренды,
**включая запущенные вручную**. В `~/.devlease/config.yaml` можно настроить
[автовыключение](docs/configuration.md#автовыключение) и [частоту замеров памяти](docs/configuration.md#мониторинг-памяти).

`devlease config` показывает настройки реестра. Например, чтобы разрешить три одновременные аренды iOS:

```sh
devlease config limit_ios 3
```

## Документация

- [Команды и коды выхода](docs/cli.md) · [Настройки и переменные окружения](docs/configuration.md)
- [AI-агенты и хуки](docs/agents.md) · [История аренд](docs/history.md)
- [Решение проблем](docs/troubleshooting.md) · [Как устроен devlease](docs/architecture.md)

## Разработка

Тесты запускают CLI, хук и веб-сервис на фиктивных устройствах. Мобильные SDK не нужны.

```sh
PYTHONPATH=src python3 -m unittest discover -s tests -v
```

Для изменения веб-интерфейса нужен [Bun](https://bun.sh/). В каталоге `web/` выполните
`bun install --frozen-lockfile`, затем `bun run build`. Сохраните собранный
`src/devlease/dashboard.html` вместе с исходниками: при установке и запуске Node.js,
Bun и доступ к CDN не нужны. `bun test` в этом же каталоге проверяет страницу в Chrome.

Лицензия: [MIT](LICENSE).
