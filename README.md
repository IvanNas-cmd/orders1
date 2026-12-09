# orders

Сквозной проект курса по бэкенду. Один сервис, который вы ведёте от первого
модуля до последнего.

Репозиторий — шаблон. Нажмите **Use this template → Create a new repository**,
назовите `orders` и дальше работайте только в своём. Можно выбрать **Private**.

## Старт

```bash
git clone git@github.com:<ваш-логин>/orders.git && cd orders

make tools     # поставить golangci-lint нужной версии (один раз)
make check     # линт + тесты: на чистом шаблоне должно быть зелено
make run       # сервис на localhost:8080
```

```bash
curl -s localhost:8080/healthz
# {"status":"ok"}
```

`make tools` кладёт линтер в `$(go env GOPATH)/bin`. Если этого каталога нет
в `PATH`, `make lint` будет твердить, что линтера нет, сколько его ни ставь —
добавьте строку в `~/.zshrc`:

```bash
export PATH="$PATH:$(go env GOPATH)/bin"
```

Путь модуля в `go.mod` остаётся `github.com/gulmix/orders` — так задумано.
Свои пакеты вы импортируете как `github.com/gulmix/orders/internal/...`, на это
же имя настроен `goimports` в `.golangci.yml`. Захотите своё — меняйте оба
места сразу: `go mod edit -module github.com/<ваш-логин>/orders` и
`local-prefixes` в `.golangci.yml`.

Добавьте преподавателя в **Settings → Collaborators**, иначе не получится
запросить ревью.

## Команды

| Команда      | Что делает                                                 |
| ------------ | ---------------------------------------------------------- |
| `make check` | **Главная.** Формат, `go.mod`, линтер и тесты — как в CI     |
| `make test`  | Тесты под `-race` с покрытием                               |
| `make race`  | Пять прогонов под `-race`: гонки любят прятаться             |
| `make run`   | Запустить сервис локально (подхватит `.env`, если он есть)  |
| `make lint`  | Только линтер (`make lint-fix` — с автоисправлением)        |
| `make fmt`   | Отформатировать код                                         |
| `make cover` | Открыть отчёт о покрытии в браузере                         |
| `make help`  | Все команды                                                 |

Всё, что проверяет CI, запускается локально: `make check` и следом
`make race` — он вынесен отдельно, чтобы главная команда оставалась
быстрой. Если что-то ловится только в CI — это баг конфигурации,
напишите в чат.

## Структура

```
cmd/orders/            composition root: собрать зависимости и запустить
internal/
  routes.go            карта URL целиком, в одном файле
  config/              конфигурация из окружения
  requestid/           сквозной идентификатор запроса
  middlewares/         request id, лог, recover
  servers/http/        http.Server, таймауты, graceful shutdown
  controllers/http/
    health/            проба /healthz — образец контроллера
    response/          единый формат ответа и коды ошибок
    order/             ← ваше: хендлеры заказов
  services/order/      ← ваше: сценарии
  repositories/order/  ← ваше: хранилище
  models/order/        ← ваше: домен
labs/                  учебные задачи, которые не являются частью сервиса
```

Зависимости идут в одну сторону: `controllers → services → repositories →
models`. Домен внизу и не знает ни о ком; всё, что снаружи, знает о нём.
Это единственное правило раскладки, которое нельзя ломать — на нём держатся
следующие модули. Сама разбивка по слоям — осознанная стартовая точка,
к ней мы вернёмся в модуле 10.

Пакеты, помеченные `← ваше`, пустые: в них лежит только объявление пакета
с описанием, что туда класть. Файлы внутри создавайте как считаете нужным.

### `labs/`

Не всё, что вы напишете за курс, — часть сервиса. HTTP-сервер на голых
сокетах, игрушечный движок хранилища и подобные задачи нужны, чтобы понять,
как оно устроено изнутри; в работающем сервисе им делать нечего. Такие
задачи живут в `labs/` — каталог проверяется `make check` наравне со всем
остальным, но ни один пакет сервиса из него ничего не импортирует.

Правило: если код решает задачу `orders` — он в `internal/`, и вы должны
уметь показать, кто его вызывает. Если это упражнение — он в `labs/`.
Задание модуля всегда говорит, куда именно, и «положил не туда» — это
замечание на ревью.

## Конфигурация

Только через переменные окружения. Локально удобно держать их в `.env`
(`cp .env.example .env`) — его подхватывает `make run`. Сам сервис никаких
файлов не читает.

| Переменная                     | По умолчанию | Назначение                                          |
| ------------------------------ | ------------ | --------------------------------------------------- |
| `ORDERS_HTTP_ADDR`             | `:8080`      | Адрес HTTP-сервера                                  |
| `ORDERS_GRPC_ADDR`             | `:9090`      | Адрес gRPC-сервера                                  |
| `ORDERS_SHUTDOWN_TIMEOUT`      | `10s`        | Таймаут graceful shutdown                           |
| `ORDERS_LOG_LEVEL`             | `info`       | `debug` / `info` / `warn` / `error`                 |
| `ORDERS_TLS_CERT_FILE`         | `""`         | Путь к TLS-сертификату (.pem/.crt)                  |
| `ORDERS_TLS_KEY_FILE`          | `""`         | Путь к приватному ключу TLS (.pem/.key)             |
| `ORDERS_TLS_CLIENT_CA_FILE`    | `""`         | Путь к CA для проверки клиентов (mTLS)              |
| `ORDERS_HEALTHCHECK_CERT_FILE` | `""`         | Клиентский сертификат для `orders healthcheck` mTLS |
| `ORDERS_HEALTHCHECK_KEY_FILE`  | `""`         | Ключ клиентского сертификата для `healthcheck` mTLS |

### Запуск в контейнерах (Docker Compose)

```bash
cp .env.example .env
make up      # сборка образа, запуск postgres + kafka + orders и ожидание healthy
make down    # остановка контейнеров (данные Postgres сохраняются в томе)
make down-v  # остановка и полное удаление тома с данными Postgres
```

Для запуска в Docker Compose с TLS/mTLS сложите сертификаты в `./certs` (каталог в `.gitignore` и `.dockerignore`), пропишите пути `/certs/...` в `.env` и запустите с override-файлом:

```bash
docker compose -f compose.yaml -f compose.tls.yaml up --build --wait
```

### Локальный запуск с TLS и mTLS

Для локального тестирования сертификаты генерируются через [mkcert](https://github.com/FiloSottile/mkcert):

1. Установите `mkcert` и локальный доверенный CA:
   ```bash
   brew install mkcert
   mkcert -install
   ```

2. Выпустите сертификат сервера и клиентский сертификат:
   ```bash
   mkcert -cert-file localhost.pem -key-file localhost-key.pem localhost 127.0.0.1
   mkcert -client billing
   ```

3. Запустите сервис с mTLS:
   ```bash
   ORDERS_HTTP_ADDR=":8443" \
   ORDERS_TLS_CERT_FILE="localhost.pem" \
   ORDERS_TLS_KEY_FILE="localhost-key.pem" \
   ORDERS_TLS_CLIENT_CA_FILE="$(mkcert -CAROOT)/rootCA.pem" \
   make run
   ```

4. Проверьте соединение:
   ```bash
   # Запрос с сертификатом клиента (200 OK):
   curl --cacert "$(mkcert -CAROOT)/rootCA.pem" \
     --cert billing-client.pem --key billing-client-key.pem \
     https://localhost:8443/healthz

   # Запрос без сертификата клиента (ошибка рукопожатия):
   curl --cacert "$(mkcert -CAROOT)/rootCA.pem" \
     https://localhost:8443/healthz
   ```

## Сдача

Задания приходят в чат курса. Один модуль — одна ветка — один PR в ваш же
`main`:

```bash
git switch main && git pull
git switch -c module-0/orders-crud
# ...работа, коммиты...
make check                              # зелено ДО пуша
git push -u origin module-0/orders-crud
gh pr create --base main
```

Имя ветки, заголовок и текст PR — на ваше усмотрение. Единственная просьба:
напишите в теле, чем проверить, что работает.

Дальше: зелёный CI → ссылка на PR в форму сдачи → ревью → после апрува
мержите сами. `main` — всегда последнее сданное состояние, с него начинается
следующий модуль.

Шаблон отдаётся один раз и не обновляется: всё, что появится в проекте после
модуля 0, пишете вы.
