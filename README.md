# flaresolverr-go

Go-порт [FlareSolverr](https://github.com/FlareSolverr/FlareSolverr) с совместимыми endpoint'ами `/`, `/health`, `/v1` и встроенным web UI для управления настройками.

## Что реализовано

- `sessions.create`
- `sessions.list`
- `sessions.destroy`
- `request.get`
- `request.post`
- `turnstile.solve` — токен Turnstile по ключу сайта, см. [Токены Turnstile](#токены-turnstile)
- пересылка обычных HTTP-запросов через пройденную проверку, см. [Пересылка запросов](#пересылка-запросов)
- кеш cookie пройденных проверок, см. [Кеш cookie](#кеш-cookie)
- часовой пояс и язык браузера по стране прокси, см. [Часовой пояс и язык](#часовой-пояс-и-язык)
- Docker-образ с проверкой работоспособности, см. [Docker](#docker)
- постоянные browser-сессии
- cookies, screenshot, `waitInSeconds`, `disableMedia`, `tabs_till_verify`
- браузерный слой полностью на Go
- при наличии `chromedriver` по умолчанию используется WebDriver backend с patched `chromedriver`
- если `chromedriver` не найден, проект пытается автоматически скачать matching driver через Chrome for Testing
- если авто-скачивание недоступно, проект откатывается к `chromedp`
- proxy auth через DevTools `Fetch.authRequired`, без Python helper-а
- Prometheus exporter на отдельном порту и Go-плагины `logger`, `error`, `prometheus`
- web UI на `/settings` и JSON API на `/api/settings`
- сохранение `init.yaml` из UI с атомарной записью на диск
- live-apply настроек для новых запросов и новых browser-session без перезапуска процесса
- hot-reload Prometheus exporter при смене `prometheus_enabled` / `prometheus_port`

## Архитектура

- HTTP API, session/storage и browser runtime реализованы на Go
- основной код модуля находится в каталоге `server/`
- browser runtime разнесён по `server/browser/webdriver`, `server/browser/geckodriver` и
  `server/browser/chromedp`; общий слой (селекторы, эвристики кликов, разделяемый JS) лежит в
  `server/browser`
- на Linux при `HEADLESS=true` используется скрытый headful-режим через `DISPLAY` или `Xvfb`, иначе
  проект откатывается к обычному Chrome headless

### Browser backends

Доступны три реализации одного интерфейса `browser.Client`:

| backend | транспорт | браузер | когда используется |
| --- | --- | --- | --- |
| `chromedriver` | W3C WebDriver поверх пропатченного `chromedriver` | Chrome / Chromium | по умолчанию |
| `geckodriver` | W3C WebDriver поверх `geckodriver` | Firefox / [Camoufox](https://github.com/daijro/camoufox) | если выбран явно или найден только Firefox |
| `chromedp` | CDP напрямую | Chrome / Chromium | автоматический fallback, если `chromedriver` недоступен |

Выбор делает `browser_backend` (`BROWSER_BACKEND`):

- `auto` (по умолчанию) — backend выводится из имени бинарника в `browser_path`
- `chromedriver` — синонимы `chrome`, `chromium`
- `geckodriver` — синонимы `firefox`, `camoufox`

`chromedp` нельзя выбрать явно: это резервный путь, на который проект переходит сам, если
`chromedriver` не найден и auto-download не сработал.

Драйверы скачиваются автоматически при `driver_auto_download: true`: `chromedriver` — по версии
локального Chrome из Chrome for Testing, `geckodriver` — последний релиз с GitHub. Оба кэшируются
локально.

## Зависимости

- Go `1.26+`
- установленный Chrome/Chromium — либо Firefox/Camoufox для geckodriver-бэкенда
- установленные `chromedriver` / `geckodriver` необязательны
- `Xvfb` опционально для Linux `HEADLESS=true`, если нет активного `DISPLAY`

## Запуск

Запуск сервера:

```bash
go run ./cmd/flaresolverr
```

После старта доступны:

- API index: `http://127.0.0.1:8191/`
- healthcheck: `http://127.0.0.1:8191/health`
- совместимый API: `http://127.0.0.1:8191/v1`
- web UI настроек: `http://127.0.0.1:8191/settings`

Пример запроса:

```bash
curl -sS -X POST http://127.0.0.1:8191/v1 \
  -H 'Content-Type: application/json' \
  --data '{"cmd":"request.get","url":"https://example.com","maxTimeout":60000}'
```

Пример чтения текущих настроек:

```bash
curl -sS http://127.0.0.1:8191/api/settings
```

## Docker

```bash
docker run -d --name flaresolverr -p 127.0.0.1:8191:8191 ghcr.io/trinity-aml/flaresolverr-go
docker compose up -d                  # то же с compose.yaml из репозитория
docker build -t flaresolverr-go .     # собрать самому
```

Внутри Chromium, драйвер и `Xvfb`; архитектуры — amd64 и arm64. Состояние видно в `docker ps`: `healthy`,
если отвечает `/health`. Настройки задаются переменными окружения. Чтобы сохранялся `init.yaml`, подключи
каталог к `/config`; он должен принадлежать пользователю с uid 1000.

## Пересылка запросов

Для программ, которым нужен обычный HTTP, а не `/v1`. Запрос с заголовком `x-hostname` уходит на указанный
сайт с тем же методом, путём, заголовками и телом, а ответ возвращается как есть, в том числе файлы:

```bash
curl -H 'x-hostname: example.com' 'http://127.0.0.1:8191/any/path?page=2'
```

Браузер запускается, только если сайт ответил проверкой. Дальше запросы идут без него, с полученными cookie
и user agent, пока сайт их принимает.

| заголовок | значение |
| --- | --- |
| `x-hostname` | сайт: `example.com` или `http://example.com:8080`; без схемы — HTTPS |
| `x-proxy` | прокси для этого запроса: `http://user:password@host:port`, `socks5://…`; иначе прокси из настроек |
| `x-bypass-cache` | `true` — не использовать сохранённые cookie и пройти проверку заново |

Тело запроса — до 32 МБ. Если проверка не пройдена или сайт недоступен, ответ — 502 с текстом ошибки в JSON.

## Кеш cookie

Cookie пройденных проверок хранятся в памяти 30 минут, отдельно для каждой пары «сайт и прокси». Пересылка
пользуется ими всегда, а `/v1` — только с `"useCache": true` и без `session`. Вместе с `returnOnlyCookies`
ответ приходит сразу, без браузера. Сохранение настроек очищает кеш.

Такие cookie действуют только с тем же IP и тем же user agent, поэтому бери из ответа и `userAgent`.

## Токены Turnstile

`turnstile.solve` решает виджет по ключу сайта и возвращает токен в `solution.turnstile_token`:

```bash
curl -sS http://127.0.0.1:8191/v1 -H 'Content-Type: application/json' \
  --data '{"cmd":"turnstile.solve","url":"https://example.com/login","sitekey":"0x4AAAAAAA…"}'
```

`url` — страница, на которой стоит виджет: ключ привязан к имени сайта. `action` и `cdata` нужны, если их
задаёт сама страница. Токен одноразовый и живёт пять минут.

## Часовой пояс и язык

Сайт видит часовой пояс и язык браузера и может сравнить их со страной IP. По умолчанию они системные. С
`browser_timezone: auto` и `browser_language: auto` они подбираются по стране прокси, а без него — по стране
самого компьютера; страну сообщает `www.cloudflare.com` через тот же прокси. Можно задать и явно:
`Europe/Berlin`, `de-DE`. Если в стране несколько поясов, берётся самый населённый.

## Конфиг

Программа читает `init.yaml`:

- сначала из текущей рабочей директории
- если там файла нет, рядом с бинарником

Приоритет настроек:

- встроенные defaults
- `init.yaml`
- переменные окружения
- CLI flags

Если `init.yaml` отсутствует, битый или содержит неверный YAML, программа не падает. Файл будет проигнорирован, а предупреждение уйдёт в лог при старте.

В репозитории лежит пример/дефолтный файл [init.yaml](init.yaml).

### Изменение настроек через web UI

Страница `/settings` позволяет:

- просмотреть текущую runtime-конфигурацию
- изменить параметры и сохранить их в `init.yaml`
- сразу применить новые настройки для новых запросов
- перезапустить Prometheus exporter на новом порту без рестарта процесса

Что применяется сразу после сохранения:

- browser/runtime-настройки для новых ephemeral browser и новых `sessions.create`
- `default proxy`
- уровень логирования
- настройки `disable_media`, `headless`, `driver_*`, `chrome_for_testing_url`
- `prometheus_enabled` и `prometheus_port`

Что требует рестарта основного процесса:

- `host`
- `port`

При сохранении через UI существующие browser-session закрываются специально, чтобы новые настройки гарантированно начали использоваться для следующих запросов.

Важно: при следующем старте процесса приоритет конфигурации не меняется. Если `HOST`, `PORT`, `HEADLESS`, `LOG_LEVEL` или другие значения заданы через environment / CLI flags, они снова перекроют сохранённый `init.yaml`.

## Переменные окружения

- `HOST`, `PORT`
- `BROWSER_BACKEND` — `auto` / `chromedriver` / `geckodriver`
- `BROWSER_PATH`
- `DRIVER_PATH`
- `DRIVER_AUTO_DOWNLOAD`
- `DRIVER_CACHE_DIR`
- `CHROME_FOR_TESTING_URL`
- `HEADLESS`
- `DISABLE_MEDIA`
- `LOG_HTML`
- `STARTUP_USER_AGENT` — фиксированный UA для всех новых браузеров
- `BROWSER_TIMEZONE`, `BROWSER_LANGUAGE` — `auto`, имя пояса и язык вроде `Europe/Berlin` и `de-DE`; пусто —
  системные
- `PROMETHEUS_ENABLED`
- `PROMETHEUS_PORT`
- `PROXY_URL`, `PROXY_USERNAME`, `PROXY_PASSWORD`
- `LOG_LEVEL`

Дополнительно читаются, но не имеют аналога в `init.yaml`:

- `CHROME_ARGS` — дополнительные флаги командной строки Chrome (chromedriver и chromedp)
- `FIREFOX_ARGS` — то же для Firefox/Camoufox (geckodriver)
- `FLARESOLVERR_TMPDIR` — корень для временных каталогов (профили, user-data-dir, логи драйвера,
  proxy-расширение). Порядок выбора: `FLARESOLVERR_TMPDIR` → `XDG_RUNTIME_DIR` → `/dev/shm`
- `DISPLAY` — если задан, переиспользуется вместо запуска своего `Xvfb`
- `LANG` — пробрасывается в `--accept-lang` / `--lang`, если не задан `browser_language`

### Поля запроса `/v1`

Помимо стандартных полей FlareSolverr (`cmd`, `url`, `session`, `maxTimeout`, `cookies`,
`postData`, `returnOnlyCookies`, `returnScreenshot`, `waitInSeconds`, `disableMedia`) поддерживаются:

- `session_ttl_minutes` — если сессия старше указанного TTL, браузер пересоздаётся на следующем
  запросе
- `tabs_till_verify` — сколько раз нажать Tab перед активацией элемента челленджа
- `useCache` — взять cookie уже пройденной проверки, см. [Кеш cookie](#кеш-cookie)
- `sitekey`, `action`, `cdata` — для `turnstile.solve`

## Безопасность

У web UI и `/api/settings` **нет встроенной аутентификации** — это осознанное решение, рассчитанное
на развёртывание в доверенной сети.

От CSRF защита есть: `POST /api/settings` требует `Content-Type: application/json` и отклоняет
кросс-сайтовые `Origin` / `Sec-Fetch-Site`. Без этого любая страница, открытая в браузере на той же
машине, могла бы подменить `browser_path` / `driver_path` и добиться выполнения произвольного
бинарника. `chrome_for_testing_url` принимается только по `https`, а размер скачиваемого архива
драйвера ограничен.

Это не заменяет сетевого ограничения доступа. Если сервис доступен не только локально:

- не публикуй `/settings` и `/api/settings` напрямую в интернет
- ограничивай доступ firewall'ом, reverse proxy ACL или VPN
- при необходимости выноси UI только на внутренний интерфейс
- учитывай, что `GET /api/settings` отдаёт пароль прокси в открытом виде
- учитывай, что пересылка открывает каждому, у кого есть доступ к порту, любые адреса, доступные этому
  компьютеру, включая локальную сеть

## Сборка

Скрипт [`build_all.sh`](build_all.sh) собирает бинарники для поддерживаемых платформ в каталог `./Dist`:

```bash
./build_all.sh
```

Текущая матрица:

- `linux`: `amd64`, `arm64`, `arm`, `386`
- `darwin`: `amd64`, `arm64`
- `windows`: `amd64`, `arm64`, `386`
- `freebsd`: `amd64`, `arm64`

Рядом с бинарниками пишется `SHA256SUMS`.

Версия проставляется на этапе линковки из `git describe --tags`. Её можно задать явно:

```bash
VERSION=v1.0.7 ./build_all.sh
```

Вне git-репозитория используется значение, вшитое в `internal/buildinfo/version.go`.

## Тесты

```bash
go test ./...          # unit-тесты
go test -race ./...    # то же с детектором гонок
go vet ./...
gofmt -l ./cmd ./server ./internal   # должно быть пусто
```

Тесты покрывают чистую логику (конфиг, настройки, метрики, хелперы challenge-пайплайна) и
`sessionStore` с подставным browser factory — браузер для них не нужен. Сам обход Cloudflare
проверяется вручную против живого сайта. Docker-образ проверяет `.github/smoke-image.sh IMAGE` (для Podman —
с `ENGINE=podman`, а собирать нужно с `--format docker`, иначе пропадёт проверка работоспособности).

## systemd

Готовый unit лежит в [`flaresolverr-go.service`](flaresolverr-go.service).

Для серверов без реального дисплея предпочтителен именно внешний `xvfb-run`, а не внутренний автозапуск `Xvfb` внутри процесса. Это ближе к Linux-режиму original FlareSolverr и обычно стабильнее на сложных Cloudflare challenge.

Ожидаемая раскладка на сервере:

- бинарник: `/opt/flaresolverr-go/flaresolverr`
- конфиг: `/opt/flaresolverr-go/init.yaml`
- рабочий каталог: `/opt/flaresolverr-go`
- данные Chrome/XDG: `/var/lib/flaresolverr`
- пользователь: `flaresolverr`
- `Xvfb` должен быть установлен в `/usr/bin/xvfb-run`

Минимальная установка:

```bash
sudo useradd --system --home /var/lib/flaresolverr --shell /usr/sbin/nologin flaresolverr
sudo mkdir -p /opt/flaresolverr-go /var/lib/flaresolverr
sudo chown -R flaresolverr:flaresolverr /var/lib/flaresolverr
sudo cp ./Dist/flaresolverr-linux-amd64 /opt/flaresolverr-go/flaresolverr
sudo cp ./init.yaml /opt/flaresolverr-go/init.yaml
sudo chmod +x /opt/flaresolverr-go/flaresolverr
sudo cp ./flaresolverr-go.service /etc/systemd/system/flaresolverr-go.service
sudo systemctl daemon-reload
sudo systemctl enable --now flaresolverr-go
```

Проверка:

```bash
curl -sS http://127.0.0.1:8191/health
sudo systemctl status flaresolverr-go
```

В этом unit переменные `HOST` / `PORT` / `HEADLESS` / `LOG_LEVEL` не заданы специально, чтобы их задавал `init.yaml`. Если нужно переопределение через `systemd`, добавляй отдельные `Environment=` строки осознанно: они имеют более высокий приоритет, чем файл.
