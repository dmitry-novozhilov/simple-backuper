# Экраны Simple Backuper v3

Снимки работающих Qt 6 Widgets в режиме offscreen, без рамки оконного
менеджера. При ширине меньше 940 px боковая навигация заменяется списком задач.
Во время операции скрыты оба варианта навигации.
Данные взяты из тестовых сценариев: часть экранов использует фиксированные
примеры, результаты копирования и статистики — временное локальное хранилище.

| Экран | 1180×760 | 720×600 |
| --- | --- | --- |
| Обзор | [Снимок](overview-1180x760.png) | [Снимок](overview-720x600.png) |
| Первый запуск | [Снимок](first-launch-1180x760.png) | [Снимок](first-launch-720x600.png) |
| Создание хранилища | [Снимок](storage-setup-1180x760.png) | [Снимок](storage-setup-720x600.png) |
| Правила | [Снимок](backup-contents-1180x760.png) | [Снимок](backup-contents-720x600.png) |
| Подготовка копии | [Снимок](backup-options-1180x760.png) | [Снимок](backup-options-720x600.png) |
| Файлы архива | [Снимок](archive-files-1180x760.png) | [Снимок](archive-files-720x600.png) |
| Восстановление | [Снимок](restore-options-1180x760.png) | [Снимок](restore-options-720x600.png) |
| Проверка | [Снимок](check-options-1180x760.png) | [Снимок](check-options-720x600.png) |
| Ход копирования | [Снимок](backup-progress-1180x760.png) | [Снимок](backup-progress-720x600.png) |
| Результат копирования | [Снимок](backup-result-1180x760.png) | [Снимок](backup-result-720x600.png) |
| Статистика: тепловая карта истории хранения | [Снимок](storage-history-1180x760.png) | [Снимок](storage-history-720x600.png) |
| Статистика: вкладка «Сжатие» | [Снимок](storage-compression-1180x760.png) | [Снимок](storage-compression-720x600.png) |

В компактном браузере архива дополнительные столбцы доступны по
горизонтальной прокрутке. Обзор не показывает заполненность или предыдущие
копии, если приложение ещё не получило эти данные.

Чтобы переснять оба размера, из корня v3 с Qt 6 Widgets и pkg-config:

```sh
dir="$PWD/docs/screenshots"
LC_ALL=ru_RU.UTF-8 SB_GUI_SCREENSHOTS="$dir" \
  SB_ARCHIVE_SCREENSHOTS="$dir" SB_EDITOR_SCREENSHOTS="$dir" \
  go test -count=1 -tags gui ./cmd/simple-backuper-gui \
  -run '^Test(LauncherNavigation|ArchiveBrowserPrototype|PriorityEditorPrototype|OperationScreensCompact|StatisticsScreens)$'

LC_ALL=C.UTF-8 SB_GUI_SCREENSHOTS="$dir" \
  go test -count=1 -tags gui ./cmd/simple-backuper-gui -run '^TestWindowWorkflow$'
```
