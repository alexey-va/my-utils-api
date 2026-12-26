package businessbot

import "testing"

func TestAnswerHTML(t *testing.T) {
	for _, test := range []struct{ name, input, want string }{
		{
			"comparison",
			"**Акт услуг**\nПодтверждает оказание услуг и их стоимость.\n\n**Акт сверки**\nПоказывает начисления, оплаты и остаток за период.",
			"<b>Акт услуг</b>\nПодтверждает оказание услуг и их стоимость.\n\n<b>Акт сверки</b>\nПоказывает начисления, оплаты и остаток за период.",
		},
		{
			"summary",
			"**Ноябрь**\nНачислено — 30000,00 ₽\nЗачтено — 20 000 ₽\nОстаток по счетам — **10000₽**\n\n*Сверка не завершена.*",
			"<b>Ноябрь</b>\nНачислено — 30\u00a0000\u00a0₽\nЗачтено — 20\u00a0000\u00a0₽\nОстаток по счетам — <b>10\u00a0000\u00a0₽</b>\n\n<i>Сверка не завершена.</i>",
		},
		{"question", "За какой месяц нужен счёт?", "За какой месяц нужен счёт?"},
		{
			"untrusted HTML and entities",
			"**ООО «А & Б» <b>**\r\n<a href=\"tg://user?id=1\">'да'</a> &lt;",
			"<b>ООО «А &amp; Б» &lt;b&gt;</b>\n&lt;a href=&#34;tg://user?id=1&#34;&gt;&#39;да&#39;&lt;/a&gt; &amp;lt;",
		},
		{
			"preserve signs and kopecks",
			"-0,05 ₽ · −1\u202f234\u00a0567,80 ₽ · +4567.09₽ · 0,00 ₽",
			"-0,05\u00a0₽ · −1\u00a0234\u00a0567,80\u00a0₽ · +4\u00a0567,09\u00a0₽ · 0\u00a0₽",
		},
		{
			"leave references intact",
			"ИП А. Б. · счёт №12345/26 от 30.11.2026 · акт_11_2026.pdf\n[PDF](https://example.org/a**b**?id=12345&sum=10000₽)",
			"ИП А. Б. · счёт №12345/26 от 30.11.2026 · акт_11_2026.pdf\n[PDF](https://example.org/a**b**?id=12345&amp;sum=10000₽)",
		},
		{
			"no cross-line or incomplete emphasis",
			"**Начало\nКонец**\n*Примечание\n**Итог** · **обрыв",
			"**Начало\nКонец**\n*Примечание\n<b>Итог</b> · **обрыв",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := answerHTML(test.input); got != test.want {
				t.Fatalf("got %q, want %q", got, test.want)
			}
		})
	}
}
