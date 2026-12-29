# Стек и архитектура HTTP-туннелей: первая итерация

Проверено 29 декабря 2026 года по официальной документации. Исходные условия: пустой репозиторий; один VPS, на котором Nginx уже принимает HTTPS для других сервисов; CLI-клиент для Bash и PowerShell; публикация локального HTTP-сервиса по автоматически назначенному поддомену. Для HTTPS выбраны бесплатные сертификаты Let's Encrypt. Ниже — проектное решение, не результат развертывания или измерений. Имена `example.com` в схемах обозначают реальный домен `votchitsev.dev`; планируемая зона туннелей — `tun.votchitsev.dev`.

## Рекомендация

Один Go-проект с двумя исполняемыми файлами: сервер на VPS и CLI-клиент для Linux и Windows. Go поддерживает обе целевые ОС и кросс-компиляцию; `net/http/httputil.ReverseProxy` предоставляет HTTP-проксирование, а `github.com/coder/websocket` — WebSocket и адаптер `NetConn` для передачи потока через него. CLI запускается из Bash или PowerShell как обычный бинарный файл, без двух отдельных реализаций клиента. Для первой версии достаточно стандартного `flag` для аргументов; отдельный CLI-фреймворк пока не нужен. [Go: платформы и сборка](https://go.dev/doc/install/source), [Go: ReverseProxy](https://pkg.go.dev/net/http/httputil), [coder/websocket: NetConn](https://pkg.go.dev/github.com/coder/websocket).

| Слой | Выбор для MVP | Причина |
| --- | --- | --- |
| Публичный вход и TLS | Существующий Nginx | Уже владеет портами 80/443; маршрутизация по `server_name` совместима с отдельным wildcard virtual host. [Nginx: server names](https://nginx.org/en/docs/http/server_names.html) |
| Сервер туннелей | Go `net/http`, слушает только `127.0.0.1:<port>` | Nginx передает запросы локальному backend; `net/http` позволяет выставить ограничения заголовков и тайм-ауты. [Go: http.Server](https://pkg.go.dev/net/http#Server) |
| Исходящий туннель клиента | WSS/WebSocket поверх существующего HTTPS | Клиент инициирует соединение с VPS, а Nginx поддерживает WebSocket Upgrade. [Nginx: WebSocket proxying](https://nginx.org/en/docs/http/websocket.html), [coder/websocket](https://pkg.go.dev/github.com/coder/websocket) |
| Домен и сертификат | `*.tun.example.com` A/AAAA → VPS; бесплатный сертификат Let's Encrypt для `*.tun.example.com` через ACME DNS-01 | Одна DNS-запись покрывает новые имена без обновления DNS на каждый туннель; wildcard-сертификат требует DNS-01. [Cloudflare: wildcard DNS](https://developers.cloudflare.com/dns/manage-dns-records/reference/wildcard-dns-records/), [Let's Encrypt: challenge types](https://letsencrypt.org/docs/challenge-types/) |
| Состояние | Память процесса для активных туннелей; локальный файл `/var/lib/tun/tokens.json` для хешей выданных токенов | Туннели исчезают при перезапуске, а право клиента подключаться сохраняется. Отдельная база данных для MVP не нужна. |

## Поток запросов и протокол

```text
посетитель → HTTPS Nginx → HTTP 127.0.0.1:порт → реестр имени → туннельный сервер
                                                              │
клиент CLI → WSS Nginx → control WebSocket ────────────────────┘
клиент CLI → WSS Nginx → data WebSocket на запрос → туннельный сервер
клиент CLI ↔ HTTP 127.0.0.1:локальный_порт
```

1. Администратор сервера выдает клиенту отдельный токен доступа описанным ниже способом. CLI по WSS регистрирует сессию; сервер проверяет токен, выделяет случайную метку, резервирует ее атомарно и возвращает URL. Публичный URL состоит из *одной* DNS-метки под `tun.example.com`, например `https://<случайная-метка>.tun.example.com`. Случайные метки генерировать через `crypto/rand`, проверять коллизии и держать список зарезервированных имен (`control`, `api`, `admin` и т. п.). [Go: crypto/rand](https://pkg.go.dev/crypto/rand), [Nginx: wildcard server names](https://nginx.org/en/docs/http/server_names.html).
2. Nginx завершает TLS и передает HTTP-запрос серверу с исходным `Host`. Сервер принимает только имя вида `<одна-метка>.tun.example.com`, ищет живую сессию и отклоняет отсутствующую. Нельзя считать любой Host, попавший в wildcard Nginx, допустимым: Nginx допускает более глубокие имена, а wildcard TLS-сертификат покрывает только один уровень. [Nginx: server names](https://nginx.org/en/docs/http/server_names.html), [Nginx: HTTPS servers](https://nginx.org/en/docs/http/configuring_https_servers.html).
3. Предлагаемый простой транспорт: одно долгоживущее control WebSocket для регистрации, уведомлений и heartbeat; отдельный data WebSocket на каждый входящий HTTP-запрос. Сервер посылает клиенту непрогнозируемый одноразовый идентификатор запроса; клиент открывает data WebSocket с авторизацией; сервер связывает его только с ожидающим запросом той же сессии. Через data-соединение передается HTTP-поток; клиент соединяет его с разрешенным локальным адресом. `websocket.NetConn` позволяет использовать его как `net.Conn`, а `ReverseProxy` — пересылать запросы и ответы средствами `net/http`. Отключить повторное использование data-соединения между запросами, задать deadline на установку канала и закрывать обе стороны при отмене. Это проектный выбор: более высокая стоимость соединений взамен отсутствия собственного мультиплексора в MVP. [coder/websocket: NetConn](https://pkg.go.dev/github.com/coder/websocket#NetConn), [Go: ReverseProxy](https://pkg.go.dev/net/http/httputil#ReverseProxy).
4. Сохранять метод, путь, query, тело, статус и нужные end-to-end заголовки; удалять hop-by-hop заголовки и не доверять входящим `X-Forwarded-*`. `ReverseProxy` документирует удаление hop-by-hop заголовков и обработку forwarding-заголовков. Публичные WebSocket-приложения, SSE, произвольный TCP/UDP и нестандартные HTTP upgrade-потоки вынести за пределы первой версии до отдельной проверки семантики и тайм-аутов. [Go: ReverseProxy](https://pkg.go.dev/net/http/httputil#ReverseProxy).

## Выдача секрета клиенту

Для MVP регистрацию пользователей через сайт не делать. Администратор через SSH запускает на VPS команду сервера вида `tun-server token create --name laptop`. Она генерирует отдельный случайный токен для этого клиента (например, 32 случайных байта через `crypto/rand`), сохраняет на VPS только его идентификатор, имя и хеш и показывает исходный токен один раз. Место хранения — локальный файл, например `/var/lib/tun/tokens.json`, доступный только сервисному пользователю (каталог `0700`, файл `0600`). Изменения файла записывать атомарно; после добавления или отзыва токена сервер перечитывает его при перезапуске. Отдельная база данных для этого объема состояния не нужна. Реестр активных туннелей остается в памяти. Это проектное решение, которое нужно реализовать; сам токен и команда пока не существуют. [Go: crypto/rand](https://pkg.go.dev/crypto/rand).

Администратор передает токен владельцу клиента по защищенному каналу. Пользователь один раз вводит его в интерактивный `tun login`; CLI сохраняет токен в приватном пользовательском конфигурационном файле и затем предъявляет его при WSS-подключении. Не передавать токен параметром командной строки, в URL или query string. Сервер сопоставляет хеш токена с сохраненным и позволяет администратору отозвать токен командой вида `tun-server token revoke <id>` с последующим перезапуском. Токен защищает регистрацию туннеля; посетители публичного URL им не аутентифицируются. [Go: user config directory](https://pkg.go.dev/os#UserConfigDir), [Go: constant-time comparison](https://pkg.go.dev/crypto/subtle#ConstantTimeCompare).

## Совместимость с действующим Nginx

Добавить два virtual host к существующему Nginx: `control.tun.example.com` для служебных WSS endpoint и `*.tun.example.com` для публичных URL. Точное имя имеет приоритет перед wildcard. Оба ведут на один локальный Go-сервер, но разные маршруты внутри него. Не занимать 80/443 вторым процессом и не менять текущие virtual host. Nginx выбирает сервер по имени; `proxy_pass` передает запрос локальному upstream. [Nginx: server names](https://nginx.org/en/docs/http/server_names.html), [Nginx: proxy_pass](https://nginx.org/en/docs/http/ngx_http_proxy_module.html#proxy_pass).

Эскиз добавляемых блоков (не готовый файл для установки: пути сертификата, порт и настройки действующего Nginx требуется подставить):

```nginx
# В контексте http {}
map $http_upgrade $tun_connection_upgrade {
    default upgrade;
    ''      close;
}

server {
    listen 443 ssl;
    server_name control.tun.example.com *.tun.example.com;
    ssl_certificate     /path/to/fullchain.pem;
    ssl_certificate_key /path/to/privkey.pem;

    location / {
        proxy_pass http://127.0.0.1:17890;
        proxy_set_header Host $host;
        proxy_set_header X-Forwarded-Proto $scheme;
        proxy_set_header X-Forwarded-For $remote_addr;
        proxy_set_header Upgrade $http_upgrade;
        proxy_set_header Connection $tun_connection_upgrade;
        proxy_http_version 1.1;
        proxy_read_timeout 75s;
        proxy_request_buffering off;
        proxy_buffering off;
        client_max_body_size 10m;
    }
}
```

Для WebSocket Nginx требует явно передать `Upgrade` и `Connection`; по умолчанию он закрывает неактивное проксированное соединение после 60 секунд, поэтому control-каналу нужны ping чаще выбранного `proxy_read_timeout` и контроль потери соединения. `proxy_http_version 1.1` оставлен для совместимости со старыми версиями Nginx. `proxy_request_buffering off` и `proxy_buffering off` полезны для потоковой передачи HTTP; при этом ограничение `client_max_body_size` задает общий предел тела, а сервер должен дополнительно ограничивать число одновременных и длительных запросов. Значения 75 секунд и 10 МБ здесь проектные примеры, не проверенные на VPS. [Nginx: WebSocket proxying](https://nginx.org/en/docs/http/websocket.html), [Nginx: proxy buffering/timeouts](https://nginx.org/en/docs/http/ngx_http_proxy_module.html), [Nginx: body size](https://nginx.org/en/docs/http/ngx_http_core_module.html#client_max_body_size).

Перед включением потребуется просмотреть действующий `nginx -T`: возможны пересечения с уже существующими `server_name`, TLS-настройками, HTTP→HTTPS redirect и глобальными лимитами. Это следствие того, что конфигурация VPS не предоставлена; показанный блок лишь определяет место интеграции.

## Wildcard DNS и выпуск TLS

Создать `A` (при наличии IPv6 — `AAAA`) для `*.tun.example.com`, указывающий на VPS. Тогда новые случайные поддомены разрешаются одной записью; сервер назначает их в памяти и не вызывает DNS API на каждую сессию. Точное DNS-имя может перекрывать wildcard; перед выбором зоны проверить существующие записи и зарезервировать служебные имена. Wildcard DNS и wildcard TLS — разные механизмы: первая маршрутизирует имена на IP, второй предъявляется клиенту при HTTPS. [Cloudflare: wildcard DNS](https://developers.cloudflare.com/dns/manage-dns-records/reference/wildcard-dns-records/), [RFC 4592](https://www.rfc-editor.org/rfc/rfc4592).

Для сертификата `*.tun.example.com` Let's Encrypt требует DNS-01: ACME-клиент временно размещает TXT под `_acme-challenge.tun.example.com`. HTTP-01 wildcard не выдает. Автоматическое продление практически требует DNS API у провайдера и ACME-клиента с поддержкой этого провайдера; учетные данные ограничить правом изменения нужной DNS-зоны/записей. Доступность API для конкретной зоны пока **не подтверждена**: возможность вручную добавлять A-записи не означает возможность автоматического DNS-01. Если API нет, варианты — делегировать `_acme-challenge` в зону с API или выполнять DNS-01 вручную при каждом продлении; второй вариант не подходит для надежной эксплуатации без оператора. Сертификат и ключ устанавливаются в Nginx, после обновления Nginx должен начать использовать новый сертификат. [Let's Encrypt: challenge types и делегирование](https://letsencrypt.org/docs/challenge-types/), [Nginx: HTTPS servers](https://nginx.org/en/docs/http/configuring_https_servers.html).

Публичные DNS-запросы к [Google DNS](https://dns.google/resolve?name=votchitsev.dev&type=NS) и [Cloudflare DNS](https://cloudflare-dns.com/dns-query?name=votchitsev.dev&type=NS) 29 декабря 2026 года вернули `ns1.reg.ru` и `ns2.reg.ru` для `votchitsev.dev`. Запросы NS и SOA для `tun.votchitsev.dev` не обнаружили отдельного делегирования: ответ содержит SOA родительской зоны. У REG.RU есть [REG.API для добавления TXT](https://www.reg.ru/reseller/api2doc), а ACME-клиент [lego поддерживает провайдера `regru`](https://go-acme.github.io/lego/dns/regru/). Таким образом, выбранный DNS подходит для автоматического DNS-01 в принципе. Доступ API в конкретном аккаунте и успешная выдача/продление сертификата публичными данными не подтверждаются.

Сертификат на `example.com` защищает только это имя, если остальные имена явно не перечислены в SAN. Сертификат на `tun.example.com` не защищает `<метка>.tun.example.com`; `*.example.com` защищает `tun.example.com`, но не `<метка>.tun.example.com`. Для выбранных публичных URL нужен `*.tun.example.com` (а для самого `tun.example.com`, если он будет использоваться, добавить его отдельным именем). Вариант URL `<метка>.example.com` потребовал бы `*.example.com`, но разместил бы туннели в общей зоне с существующими сервисами. [Certbot: покрытие wildcard](https://certbot.eff.org/instructions?os=freebsd&tab=wildcard&ws=webproduct).

## Безопасность, приватность и злоупотребления

- **Доступ к туннелю.** Секрет CLI аутентифицирует *владельца туннеля*, но сам публичный URL доступен любому, кто его знает или угадал. Случайная длинная метка уменьшает угадывание, но не заменяет авторизацию к приложению. Для приватного сервиса предусмотреть отдельную защиту посетителя (например, пароль на туннель) уже на первом этапе, если это требование продукта. Метку генерировать криптографическим RNG. [Go: crypto/rand](https://pkg.go.dev/crypto/rand).
- **Раскрытие адресов.** Сертификат на wildcard публикует в CT имя `*.tun.example.com`, а не каждую случайную метку, поскольку сертификат выдается на wildcard. Но URL может попасть в историю браузера, access log, Referer, скриншоты или быть раскрыт самим приложением. Let's Encrypt отправляет выданные сертификаты в публичные CT logs. Не обещать клиенту анонимность или секретность только из-за случайного URL. [Let's Encrypt: CT logs](https://letsencrypt.org/docs/ct-logs/).
- **Изоляция.** Сервер принимает WSS только с действительным секретом, проверяет привязку data-канала к сессии и одноразовому запросу, очищает неподтвержденные ожидания. Клиент ограничивает локальную цель `localhost`/`127.0.0.1`/`::1` и явно указанный порт, чтобы удаленный сервер не мог через него обращаться к произвольной локальной сети. Не помещать секрет в URL, query string или access log; хранить его вне репозитория и обеспечить ротацию.
- **Пределы ресурсов.** Лимит активных туннелей на учетную запись, одновременных запросов, размера тела/заголовков, времени ожидания data-канала и idle-времени. Nginx может ограничивать частоту запросов по IP через `limit_req`; Go `http.Server` предоставляет `ReadHeaderTimeout` и `MaxHeaderBytes`. На неизвестный поддомен возвращать одинаковый нейтральный ответ без подробностей о реестре. [Nginx: limit_req](https://nginx.org/en/docs/http/ngx_http_limit_req_module.html), [Go: http.Server](https://pkg.go.dev/net/http#Server).
- **Публичный хостинг.** Открытый URL можно использовать для фишинга, вредоносного контента и перегрузки VPS. Для MVP ограничить выдачу токенов доверенными пользователями, вести минимальные метаданные сессий и счетчики, предусмотреть отзыв токена/закрытие туннеля и контакт для жалоб. IP-лимит сам по себе не ограничивает расход полосы или долгие запросы; нужны квоты на уровне приложения.

## Границы MVP и дальнейшие шаги

MVP: один VPS, один экземпляр сервера, эфемерные случайные имена, только HTTP/HTTPS на публичном входе, один явно заданный локальный HTTP-порт на клиенте, CLI для Linux и Windows, регистрация по выданному токену, статус URL и корректное закрытие сессии. Не обещать постоянное имя или сохранение активного туннеля после перезапуска; выданные токены хранятся отдельно и сохраняются. В первую приемку включить запросы GET/POST с телом, конкурентные запросы, потерю клиента, 404/502 для неактивного туннеля, проверку WSS за действующим Nginx и продление сертификата. Детали HTTP upgrade, SSE, длительной загрузки и HTTP/2 к локальному сервису требуют отдельной проверки до обещания поддержки. [Go: ReverseProxy](https://pkg.go.dev/net/http/httputil#ReverseProxy), [Nginx: proxy module](https://nginx.org/en/docs/http/ngx_http_proxy_module.html).

Позже: постоянные зарезервированные имена и база данных; учетные записи и токены с отзывом; авторизация посетителей; отдельные лимиты по пользователю и поддомену; метрики и аудит; дополнительные локальные цели; публичные WebSocket/SSE; несколько серверов с общей регистрацией и маршрутизацией; альтернативный транспорт HTTP/2 CONNECT при подтвержденной поддержке всей цепочкой proxy. Последний пункт не требуется для первой итерации.

**Осталось проверить перед развертыванием:** доступ REG.API из места запуска ACME-клиента, пробную выдачу `*.tun.votchitsev.dev` через `lego regru`, затем автоматический запуск `renew` и загрузку обновленного сертификата в Nginx. Доступ к аккаунту и фактическую работу продления нельзя установить по публичным DNS-записям. [lego: reg.ru](https://go-acme.github.io/lego/dns/regru/), [Let's Encrypt: DNS-01](https://letsencrypt.org/docs/challenge-types/).
