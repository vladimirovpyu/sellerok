package core

import (
	"errors"
	"fmt"
)

// permanentError помечает ошибку как неисправимую повторной попыткой.
type permanentError struct {
	err error
}

// Error реализует error.
func (e *permanentError) Error() string { return e.err.Error() }

// Unwrap позволяет использовать errors.Is/errors.As с исходной ошибкой.
func (e *permanentError) Unwrap() error { return e.err }

// Permanent оборачивает ошибку как неустранимую: повторная обработка того же
// события с теми же данными гарантированно даст тот же результат.
//
// Применяется для ошибок конфигурации (отсутствует bot_token, некорректный
// chat_id и т.п.). Без этого признака диспетчер повторял бы такое событие
// max_attempts раз, расходуя лимиты внешних API впустую.
func Permanent(err error) error {
	if err == nil {
		return nil
	}

	return &permanentError{err: err}
}

// Permanentf создаёт неустранимую ошибку с форматированием.
func Permanentf(format string, args ...any) error {
	return Permanent(fmt.Errorf(format, args...))
}

// IsPermanent сообщает, помечена ли ошибка как неустранимая.
func IsPermanent(err error) bool {
	var target *permanentError

	return errors.As(err, &target)
}
