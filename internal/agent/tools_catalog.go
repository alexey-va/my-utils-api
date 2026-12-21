package agent

import "github.com/alexey-va/my-utils-api/internal/openrouter"

func ToolDefinitions(notificationsEnabled bool) []openrouter.Tool {
	type property = map[string]any
	definition := func(name, description string, properties property, required ...string) openrouter.Tool {
		parameters := map[string]any{"type": "object", "properties": properties, "additionalProperties": false}
		if len(required) > 0 {
			parameters["required"] = required
		}
		return openrouter.Tool{Type: "function", Function: openrouter.ToolFunction{Name: name, Description: description, Parameters: parameters}}
	}
	text := func(description string) property { return property{"type": "string", "description": description} }
	enumText := func(description string, values ...string) property {
		return property{"type": "string", "description": description, "enum": values}
	}
	integer := func(description string) property { return property{"type": "integer", "description": description} }
	tools := []openrouter.Tool{
		definition("list_exercises", "Список упражнений в дневнике.", property{}),
		definition("create_exercise", "Создать упражнение, если его ещё нет. Если пользователь уже дал тренировочные данные, после создания сразу вызови log_workout без подтверждения.", property{"name": text("Название"), "muscle_group": enumText("Группа мышц", "arms", "back", "chest", "core", "legs", "other", "shoulders")}, "name"),
		definition("rename_exercise", "Переименовать упражнение.", property{"current_name": text("Текущее название"), "new_name": text("Новое название"), "muscle_group": text("Группа мышц")}, "current_name", "new_name"),
		definition("delete_workout", "Удалить запись за день. Если краткое название подходит нескольким упражнениям, сначала получи выбор пользователя, если он ещё не определён текущим диалогом или сохранённым фактом о названии. Не выбирай разновидность по общему знанию о тренировках.", property{"exercise_name": text("Упражнение"), "performed_on": text("Дата YYYY-MM-DD")}, "exercise_name"),
		definition("log_workout", "Записать тренировку. Сокращение пользователя A/B, включая A/A, передавай как 3*A/B: три рабочих подхода и последний max-подход. Перечисление «10 и 10», явные два подхода или продолжение такого режима через «тоже» — точный список 70 10/10; «12 и 10» — 70 12/10. Инструмент без множителя никогда не добавляет подходы. Другие примеры: 70 3*10/12, 70 3*10/10, 70 7/7/7 или 70/75/80 10/10/10.", property{"exercise_name": text("Упражнение"), "notation": text("Вес и точный список подходов; стандартная схема только с множителем 3*"), "date": text("Дата YYYY-MM-DD")}, "exercise_name", "notation"),
		definition("copy_workout", "Скопировать подходы из дневника. Без source_date — последняя сессия ДО date. При исправлении веса source_date=date сохраняет подходы этой записи. Для переноса даты копируй с явной source_date, затем удали исходную запись в том же плане. Для относительного веса используй weight_delta_kg; для новых повторений с прошлым весом — repetitions. Итоговый вес вычисляет сервер. Не сочиняй notation из summary.", property{"exercise_name": text("Упражнение"), "date": text("Целевая дата YYYY-MM-DD"), "source_date": text("Точная дата источника YYYY-MM-DD, только для выбранной пользователем записи"), "weight_kg": property{"type": "number", "description": "Новый абсолютный вес в кг, только если пользователь его назвал; несовместим с weight_delta_kg"}, "weight_delta_kg": property{"type": "number", "description": "Изменение прошлого веса в кг: +4 для на 4 кг больше, -2 для на 2 кг меньше. Не итоговый вес. Несовместим с weight_kg"}, "repetitions": text("Повторения без веса. Сокращение пользователя A/B — 3*A/B, включая A/A. Перечисление «10 и 10» — 10/10, «12 и 10» — 12/10: ровно два подхода. Без множителя всегда точный список. Без поля сохраняются подходы источника")}, "exercise_name", "date"),
		definition("get_conversation_history", "Точный архив этого чата, включая неудачные вызовы и сжатую историю. Обязателен для вопросов о прежних попытках/ошибках/JSON. Только этот чат; листай next_before_id.", property{"limit": integer("1–100 сообщений, по умолчанию 100"), "before_id": integer("Сообщения строго до ID, для следующей страницы")}),
		definition("get_progress", "Прогресс по одному упражнению за последние сессии.", property{"exercise": text("Упражнение"), "recent_sessions": integer("Количество сессий")}, "exercise"),
		definition("get_days", "Записи за дни. days — даты YYYY-MM-DD через запятую. Без days — сегодня.", property{"days": text("Даты через запятую")}),
		definition("log_body_weight", "Записать вес тела, не вес на штанге.", property{"weight_kg": property{"type": "number"}, "date": text("Дата YYYY-MM-DD")}, "weight_kg"),
		definition("get_body_weight", "История веса тела за последние дни.", property{"recent_days": integer("Количество дней")}),
		definition("remember_fact", "Запомнить долгосрочный факт о пользователе.", property{"content": text("Факт")}, "content"),
		definition("forget_fact", "Забыть факт по fact_id.", property{"fact_id": text("ID факта")}, "fact_id"),
		definition("send_rich_message", "Сообщение с кнопками.", property{"text": text("Текст"), "buttons": text("Кнопки: Текст:callback,Ещё:callback;Ниже:callback")}, "text"),
		definition("send_progress_chart", "PNG-график прогресса и отправка в чат.", property{"exercise_name": text("Упражнение"), "recent_sessions": integer("Количество сессий")}, "exercise_name"),
		definition("estimate_1rm", "Оценка одноповторного максимума по последней или указанной сессии.", property{"exercise_name": text("Упражнение"), "date": text("Дата YYYY-MM-DD")}, "exercise_name"),
	}
	if notificationsEnabled {
		tools = append(tools,
			definition("send_weekly_health_report", "Отправить в текущий чат те же два PNG шагов и веса, что приходят по субботам.", property{}),
			definition("send_notification", "Сразу отправить сообщение в чат.", property{"message": text("Сообщение")}, "message"),
			definition("schedule_notification", "Напоминание на время deliver_at в ISO datetime.", property{"message": text("Сообщение"), "deliver_at": text("ISO datetime")}, "message", "deliver_at"),
			definition("cancel_notification", "Отменить напоминание по workflow_id.", property{"workflow_id": text("Workflow ID")}, "workflow_id"),
		)
	}
	for index := range tools {
		switch tools[index].Function.Name {
		case "rename_exercise", "delete_workout", "log_workout", "copy_workout", "get_progress", "estimate_1rm":
			props := tools[index].Function.Parameters["properties"].(map[string]any)
			props["exercise_id"] = text("Точный ID из свежего списка упражнений. Предпочитай его для существующего упражнения; не выдумывай. Имя остаётся подписью.")
		}
	}
	return tools
}

func isImmediateReturn(name string) bool {
	switch NormalizeToolName(name) {
	case "send_rich_message", "send_progress_chart", "send_weekly_health_report", "estimate_1rm":
		return true
	default:
		return false
	}
}
