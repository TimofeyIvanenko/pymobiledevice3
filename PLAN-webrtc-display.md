# План перевода display serve-web на WebRTC

Статус: план реализации; поведение библиотеки в этой ветке пока не меняется.
Проверено 27 ноября 2026 года. Под `genomics-dongle` в запросе понимается
`nomix-ai/nomix-dongle`, обсуждавшийся в этом чате.

## 1. Проверенная исходная точка

- Ветка: `codex/display-webrtc`.
- Основа: официальный `doronz88/pymobiledevice3/master`, commit
  `9d54c30ed2a37c761ec43dbdb9eeaaa613daecb2` от 26 ноября 2026 года.
  SHA проверен через `git ls-remote upstream refs/heads/master` после `git fetch upstream master`.
- Референс: `nomix-ai/nomix-dongle`, ветка `codex/video-only`, commit
  `399a4b496584f8410bb152796a23b3ac2741ae7d`.
- Старый `codex/serve-web-userspace-reconnect` не является основой новой ветки.
  Его изменения автоматически не переносятся.

Сейчас `serve-web` получает RTP/HEVC от DisplayService, собирает access units и
передаёт их через HTTP `/stream.bin`. Браузер декодирует видео через WebCodecs.
Аудио идёт отдельным PCM-потоком `/audio.bin`; управление, clipboard и accessibility
используют HTTP. Это подтверждено текущими `screen_stream.py`, CLI и ресурсами viewer.

Заменяется доставка видео из ПК в браузер. USB/userspace-туннель, DisplayService,
сессии телефона, его RTCP, выбор дисплея и кодирование H.265 на iPhone сохраняются.

## 2. Целевая архитектура

```text
iPhone / DisplayService / H.265
    -> официальный ScreenStreamServer и его /stream.bin
    -> небольшой Go publisher: HEVC access units -> официальный LiveKit SDK/Pion
    -> LiveKit SFU
    -> LiveKit JS SDK -> HTMLVideoElement -> существующий renderer viewer

viewer -> прежний HTTP origin -> touch / key / button / clipboard / accessibility
```

Первый backend — LiveKit, как в референсе. Отдельный direct-P2P backend не входит
в эту задачу. LiveKit URL и credentials задаются конфигурацией; SFU не запускается
скрыто самим `serve-web`.

Выбирается Go helper, а не новый Python WebRTC engine: проверенный референс уже
использует официальный путь публикации готового H.265 без перекодирования.
Текущая документация LiveKit перечисляет public pre-encoded API для Go, Rust и C++;
доступность эквивалентного Python API не предполагается без отдельной проверки.
Python остаётся владельцем устройства и жизненного цикла команды.

Для разработки добавить явный режим `--video-transport webrtc`; старый режим
обозначить `webcodecs`. Переключение режима по умолчанию — последний отдельный шаг
после приёмки. Не делать неявный fallback на другой транспорт при ошибке WebRTC.

Обычная установка и Python 3.9+ продолжают работать без Go. WebRTC-режим требует
подготовленный helper и доступный LiveKit. При отсутствии конфигурации CLI выдаёт
понятное сообщение и не подключается к телефону ради заведомо неработающего режима.

## 3. Что переносить из nomix-dongle

| Механизм | Решение |
| --- | --- |
| `NewLocalSampleTrack`, H.265, `PublishTrack`, RTCP callback | Переиспользовать официальный SDK и проверенную схему вызовов |
| Чтение `/stream.bin`, length-prefixed NAL -> Annex B | Перенести небольшой адаптер с проверкой размеров |
| VPS/SPS/PPS перед ключевым кадром | Сохранить |
| Ограниченный GOP cache для первого изображения | Сохранить функцию; инвалидировать при смене конфигурации/источника |
| Запрос нового IDR через `/pli` | Использовать официальный HTTP endpoint и его штатную логику |
| Собственные RTP/RTCP/RCTL телефона | Не переносить; они уже реализованы upstream |
| Вызов Nomix `/api/v1/start`, identity `phone`, версия `dongle-0.1` | Не встраивать в общее ядро; это отдельная интеграция продукта |
| Жёсткий cap 1 Мбит/с и monkeypatch private helper | Не переносить как обязательное условие |
| Synthetic P, CABAC, POC/diverged/broken | Не переносить в базовый вариант автоматически |
| Replay полного GOP на каждый PLI | Заменить явным bootstrap-запросом viewer |
| Clamp длительности кадров 5–200 мс | Не копировать; задать проверенную временную шкалу |
| `frames_repeat=1`, `key_every=10` | Не объявлять без соответствующего поведения; это контракт Nomix, не LiveKit |
| Bash supervisor | Не переносить внутрь библиотеки; helper управляется командой Python |

Точка старта зависимостей helper — версии проверенного референса:
LiveKit Go SDK `v2.18.1`, protocol `v1.49.0`, Pion WebRTC `v4.2.22`, RTCP `v1.2.18`.
Зафиксировать их в отдельном `go.mod`/`go.sum`; не изменять Go dependencies других
репозиториев. Версии LiveKit server и JS SDK записать в интеграционной матрице.

## 4. Совместимость с актуальным ScreenStreamServer

Go reader должен разбирать тип сообщения, а не отбрасывать первый байт, как сейчас
делает старый референс:

| Тип | Содержимое | Обработка |
| --- | --- | --- |
| 0 | HEVC key AU | Отправить с актуальными VPS/SPS/PPS; обновить GOP |
| 1 | HEVC delta AU | Отправлять только при корректной цепочке ссылок |
| 2 | HEVC key AU с reset | Начать новую последовательность; сбросить несовместимый кэш |
| 3 | JSON decoder config, включая `display` при наличии | Обновить конфигурацию и её поколение; это не HEVC |
| 4 | JSON `rotation` | Передать viewer как состояние; это не HEVC |
| 5 | JSON `online`, возможен `disconnected` | Обновить состояние источника; это не видеокадр и не периодический heartbeat |

При старте использовать `/codec` для исходной конфигурации. Различать размер
закодированного кадра из SPS и размер/ориентацию физического дисплея из `display`.
Не сохранять дефолт 752 x 1344 для всех телефонов. Для размера HEVC сначала проверить
готовые средства закреплённых dependencies; при их отсутствии переиспользовать
проверенную часть SPS reader референса без генератора skipped pictures.

Обновление VPS/SPS/PPS, смена дисплея и reset отделяют старый GOP от нового.
При необходимости перепубликации track viewer должен корректно сменить дорожку.
Нельзя отдавать кэш старого дисплея после новой конфигурации.

В исходном протоколе нет явного capture timestamp на каждый AU. Для первой версии
использовать монотонную шкалу поступления AU и явно документировать её смысл.
Паузы не сжимать произвольным clamp. Для bootstrap определить отдельную политику
RTP timestamps и pacing; сверить её с закреплённым SDK и проверить в браузерах.
Не обещать измерение glass-to-glass latency по времени приёма AU.

## 5. Неподвижный экран и первое изображение

Базовый вариант допускает тишину на неизменившемся экране. Viewer сохраняет
последнюю картинку, а доступность источника получает из его состояния и жизненного
цикла соединений. Наличие комнаты или новой даты отображения старых пикселей
не является подтверждением нового capture.

При подписке или возврате viewer выполнить защищённый HTTP
`POST /webrtc/bootstrap` на тот же origin. Python передаёт запрос helper; helper
отправляет актуальный ограниченный GOP, если он есть. При пустом/невалидном кэше
используется штатный запрос ключевого кадра и ожидание готовности источника.
Первый холодный старт измеряется отдельно от поздней подписки к прогретому потоку.

Запросы объединяются, но новый viewer не должен ждать глобальный восьмисекундный
cooldown. Обычный PLI передаётся upstream для recovery; он сам по себе не должен
безусловно запускать бесконечные replay GOP. Событие `OnLocalTrackSubscribed`
не использовать как универсальный сигнал каждого нового зрителя: оно не покрывает
проверенные hidden/once-ever сценарии.

Если эта схема не проходит браузерную приёмку, не маскировать проблему дополнительными
таймерами. Отдельно сравнить её с режимом повторов из референса. Включение synthetic
возможно только как явный, отдельно проверенный режим вместе со всем необходимым
resync. Не переносить половину этой подсистемы.

Внешний viewer, включая панель Nomix, должен реализовать тот же bootstrap-контракт
или согласованный адаптер. Его совместимость не следует автоматически из успешной
публикации в LiveKit. Изменения JPEG/Defer/multiview в NomixClicker не входят в эту
ветку; для интеграции отдельно согласовать freshness и состояние источника.

## 6. Viewer, управление и звук

- Добавить защищённый `/webrtc/config`: URL, subscribe-only token, ожидаемый
  publisher/track и версия метаданных. Не передавать браузеру publisher token
  или ключ подписи токенов.
- Публикующий и зрительский credentials получать из явной конфигурации/поставщика
  токенов. Не копировать Nomix handshake в CLI. Учесть перевыдачу credentials при
  новом join; долгоживущую сессию не обрывать только из-за TTL начального токена.
- Передавать через стандартные participant attributes версионированное состояние
  `pmd3.source`: поколение конфигурации, online/disconnected, дисплей и rotation.
  Publisher token должен разрешать обновление собственных attributes.
- Заменить в WebRTC-режиме `fetch('/stream.bin')` и `VideoDecoder` на подписку
  через официальный JS SDK и скрытый `HTMLVideoElement` с MediaStream.
- Сохранить существующие `drawFrame`/crop compensation/rotation/zoom/PNG screenshot
  через адаптер renderer к video element и `requestVideoFrameCallback`. Не требовать
  `VideoDecoder` или `VideoFrame` для нового video path; владение и `close()` у
  VideoFrame не переносить на HTMLVideoElement.
- Проверить геометрию касаний при повороте, смене дисплея и изменении разрешения.
  Прежние `/touch`, `/key`, `/button`, clipboard и accessibility остаются на HTTP.
- Сохранить password, origin checks, HTTPS и secure-context возможности clipboard.
  Внутреннее подключение helper к источнику должно работать и с Basic auth/HTTPS,
  без отключения существующих проверок для внешнего viewer.
- Аудиосессию телефона и `/audio.bin` на первом этапе сохранить. Она участвует
  в текущем pipeline даже без звука в браузере. Перекодирование AAC-ELD/PCM в Opus
  и перенос аудио в WebRTC — отдельное расширение. Проверить звук и A/V offset;
  недопустимая регрессия блокирует переключение дефолта.
- Проверять H.265 в реальном Chrome и Safari/WebKit. Не добавлять молчаливое
  H.265 -> H.264 перекодирование на ПК при отсутствии поддержки браузера.

## 7. План изменений по файлам

| Файл/каталог | Планируемая ответственность |
| --- | --- |
| `pymobiledevice3/cli/developer/core_device.py` | Только CLI options, проверки конфигурации и вызов orchestration |
| `pymobiledevice3/services/screen_webrtc.py` (новый) | Запуск/остановка helper, конфигурация, bootstrap и состояние; без дублирования DisplayService |
| `pymobiledevice3/remote/core_device/screen_stream.py` | Сохранить device pipeline; добавить hooks/HTTP endpoints конфигурации и bootstrap |
| `misc/webrtc-publisher/` (новый) | Отдельный Go module: reader текущего framing, HEVC adapter, cache, LiveKit publisher |
| `pymobiledevice3/resources/serve_web/viewer.js` | Выбор транспорта, подключение SDK, renderer adapter, bootstrap, lifecycle |
| `pymobiledevice3/resources/serve_web/viewer.html` и соседний `viewer.css` | Минимальные изменения media element и состояния соединения |
| `pymobiledevice3/resources/serve_web/vendor/` и `pyproject.toml` | Закреплённый официальный JS SDK с лицензией и package-data; без обязательного CDN |
| `tests/remote/core_device/` | Контракты framing/state/bootstrap/lifecycle и регрессии прежнего транспорта |
| `misc/webrtc-publisher/` tests | Parser, HEVC и RTP timeline; loopback интеграция с LiveKit |
| Browser integration harness | Chrome/WebKit, холодный/поздний viewer, тишина, resume, rotation и control geometry |
| `docs/guides/screen-mirroring.md`, `mkdocs.yml` при новом guide | Установка helper, SFU, режимы, совместимость и диагностика |

Размещение новых файлов уточняется при реализации по соседним patterns, без
реорганизации существующих модулей. Новые imports не должны менять поведение
команд, которым WebRTC не нужен; учитывать lazy imports Python 3.15.

Helper управляется `asyncio.create_subprocess_exec`, не блокирует event loop.
Конфигурация и небольшие команды bootstrap/stop могут идти через stdin как JSON
lines; stdout — машинное состояние, stderr — логи. Видеоданные на первом этапе
читаются из существующего loopback HTTP endpoint: дополнительный бинарный IPC
и обход сборки AU upstream не нужны.

Путь к helper задаётся явно; runtime не требует Go compiler. Первым шагом достаточно
документированной сборки для разработки. До переключения дефолта подготовить
воспроизводимые binaries и smoke checks для macOS arm64/amd64, Linux arm64/amd64
и Windows amd64; отсутствие платформенной поддержки должно быть явным.

## 8. Порядок реализации

1. Зафиксировать baseline: текущий WebCodecs viewer, кодеки, звук, геометрию,
   первый кадр, PLI, байты, CPU/RSS. Использовать одинаковые устройства и сцены.
2. Реализовать и протестировать reader типов 0-5, config generation и ограниченный
   GOP cache. Никакой новой сессии телефона, synthetic или Nomix API на этом этапе.
3. Добавить публикацию H.265 через закреплённый Go SDK, feedback через `/pli`,
   правдивые размеры и временную шкалу. Проверить loopback SFU без телефона.
4. Включить явный `webrtc` режим, orchestration helper, `/webrtc/config` и bootstrap.
   Добавить LiveKit JS client к существующему renderer; сохранить HTTP controls.
5. Пройти статический экран, поздних зрителей, resume, конфигурационные события,
   звук/геометрию и штатный CLI `--reconnect` с тем же UDID.
6. Проверить интеграцию с внешним viewer через документированный контракт.
   Для Nomix отдельно подтвердить JPEG, Defer и multiview; не объявлять их
   автоматически поддержанными одним наличием H.265 track.
7. Только после приёмки переключить выбранный video path в этой ветке на WebRTC,
   оставить явный legacy режим и обновить guide/CLI help. Затем решать, что можно
   удалить из старого video decoder path; общий renderer/audio/control не удалять.

Каждый шаг — отдельное небольшое изменение с соответствующими проверками.
Этот план не требует изменения приложений на iPhone, WDA или HID-адаптера Nomix.

## 9. Приёмка

| Сценарий | Критерий |
| --- | --- |
| Framing 0-5 | JSON не попадает в HEVC parser; reconfigure/reset не используют старый GOP |
| Два и более зрителей | Один DisplayService pipeline на устройство; независимое отключение зрителей |
| Поздний viewer на неподвижном экране | Актуальная картинка из кэша без движения телефона; измерить p50/p95 против baseline; восьмисекундное ожидание не принимается |
| Статика дольше двух минут | Картинка сохраняется; нет бесконечного PLI/replay, ложного offline и повторных media restarts из-за отсутствия движения |
| Resume и потери | Правильная цепочка ссылок, ограниченные буферы, отсутствие постоянного повторения старого изображения |
| Config/rotation/display change | Верная картинка, orientation, screenshot и координаты касаний |
| Отключение и `--reconnect` | Штатное завершение/повтор CLI; helper не остаётся сиротой; подключается тот же UDID |
| HTTP password/HTTPS | Работают viewer, helper, bootstrap, controls и clipboard при прежних правилах доступа |
| Chrome и Safari/WebKit | Полный streaming тест; проверка capabilities сама по себе недостаточна |
| Аудио | Существующий звук работает; A/V offset сравнен с baseline |
| Ресурсы | Учитываются реальные сетевые bytes, включая replay; нет host video transcode |
| 20 телефонов | Отдельный нагрузочный прогон всей принятой конфигурации; однотелефонные результаты не объявляются доказательством ёмкости |

Выполнять `pyright --venvpath .` по правилам репозитория; при изменении Python —
целевые pytest. JS проверять синтаксически и браузерными тестами, helper — `go test`
и `go vet`. Для этого planning-only commit проверить Markdown, ссылки/пути,
отсутствие runtime diff и доступные обязательные проверки репозитория.

## 10. Источники и ограничения доказательств

- [Актуальная официальная основа](https://github.com/doronz88/pymobiledevice3/commit/9d54c30ed2a37c761ec43dbdb9eeaaa613daecb2).
- [ScreenStreamServer и framing](https://github.com/doronz88/pymobiledevice3/blob/9d54c30ed2a37c761ec43dbdb9eeaaa613daecb2/pymobiledevice3/remote/core_device/screen_stream.py).
- [Текущий browser viewer](https://github.com/doronz88/pymobiledevice3/blob/9d54c30ed2a37c761ec43dbdb9eeaaa613daecb2/pymobiledevice3/resources/serve_web/viewer.js).
- [Проверенный nomix-dongle reference](https://github.com/nomix-ai/nomix-dongle/tree/399a4b496584f8410bb152796a23b3ac2741ae7d).
- [Официальный LiveKit pre-encoded API](https://docs.livekit.io/transport/media/pre-encoded/).
- [Предыдущий аудит с результатами опытов](https://app.notion.com/p/424ce96b889881159231c3d4d9208d2c).

Предыдущий локальный Chrome опыт подтвердил работоспособность тишины без synthetic,
но простой replay cooldown дал 8,54 секунды до первого кадра позднего зрителя.
Это обосновывает явный bootstrap, а не готовность новой реализации. Полный Safari,
физический reconnect и 20 телефонов в рамках этого плана ещё не проверялись.
