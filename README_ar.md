<div align="center">

<img src="imgs/crosslink.svg" alt="CrossLink" width="100%">

[English](README.md) · [中文](README_zh.md) · [한국어](README_ko.md) · [العربية](README_ar.md)

[![CI](https://github.com/HotRiceNoodles/CrossLink/actions/workflows/ci.yml/badge.svg)](https://github.com/HotRiceNoodles/CrossLink/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/HotRiceNoodles/CrossLink)](https://github.com/HotRiceNoodles/CrossLink/releases)
[![Go](https://img.shields.io/badge/Go-1.26.2%2B-00ADD8?logo=go&logoColor=white)](go.mod)
[![License](https://img.shields.io/badge/License-Apache_2.0-blue)](LICENSE)

# CrossLink · بوابة ذكاء اصطناعي تستضيفها بنفسك

استخدم مكتبة OpenAI أو Anthropic الموجودة في تطبيقك للتعامل مع نماذج من مزوّدين مختلفين. تتولى CrossLink تحويل البروتوكولات والانتقال إلى مزوّد بديل عند التعطل. ومن لوحة واحدة تدير مفاتيح API والاستخدام وصلاحيات أدوات MCP.

**[البدء السريع](#البدء-السريع) · [تجربة محلية](#تجربة-محلية) · [ربط نموذج حقيقي](#ربط-نموذج-حقيقي) · [نقل التطبيقات](#نقل-التطبيقات) · [توافق العملاء](#توافق-عملاء-الذكاء-الاصطناعي) · [التوثيق](docs/README.md)**

</div>

<div dir="rtl">

<table align="center">
  <tr>
    <td align="center"><sub>راعي المشروع</sub><br><a href="https://geekhoner.com/"><strong>GEEKHONER</strong></a></td>
    <td>استخدم GPT وClaude وGemini وDeepSeek عبر واجهة برمجة واحدة متوافقة مع OpenAI.</td>
  </tr>
</table>

## لماذا CrossLink

| ما تحتاج إليه | كيف تعمل البوابة |
|---|---|
| استدعاء DeepSeek عبر مكتبة Anthropic | تحويل ثنائي الاتجاه بين OpenAI Chat Completions وAnthropic Messages يشمل البث واستدعاء الأدوات. |
| استمرار الخدمة عند تقييد الطلبات | اربط عدة مزوّدين بنموذج واحد. تختلف فترات الانتظار عند بلوغ حد الطلبات وعند نفاد الحصة، وتعرض ترويسات الرد تفاصيل التحويل. |
| تخصيص الأدوات لكل فريق | السماح بأدوات MCP أو حظرها حسب المفتاح أو الفريق أو الدور مع تسجيل الاستدعاءات. |
| اكتشاف بيانات الاعتماد داخل الطلبات | اضبط قواعد كل نموذج لحظر الطلب أو إخفاء البيانات الحساسة أو تسجيل المطابقة. |
| متابعة التكلفة والسرعة | راقب الطلبات واستهلاك الرموز والتكلفة وزمن وصول أول رمز ونسبة الأخطاء. |

اربط OpenAI وAnthropic وAzure OpenAI وDeepSeek وQwen وOllama وغيرها من الخدمات المتوافقة مع OpenAI.

<p align="center">
  <img src="imgs/Dashboard.png" alt="لوحة الاستخدام والتكلفة وزمن الاستجابة" width="840">
</p>

## البدء السريع

استخدم طرفية Linux محلية فيها Git وBash وcurl وDocker Engine 23 أو أحدث وDocker Compose v2. تأكد من نجاح `docker info` ومن أن **المنفذ 80 متاح**. يشغّل Compose كلاً من PostgreSQL وRedis.

<div dir="ltr">

```bash
git clone https://github.com/HotRiceNoodles/CrossLink.git
cd CrossLink
bash scripts/install.sh
curl -fsS http://localhost/health
```

</div>

اختر وضع `docker` الافتراضي واتبع تعليمات كلمات المرور. تشير النتيجة `{"status":"ok"}` إلى جاهزية البوابة. سجّل دخولك إلى [لوحة التحكم](http://localhost) باسم `admin` وكلمة المرور `ADMIN_PASSWORD` من ملف `.env` في جذر المستودع، ثم غيّرها عند الطلب.

> احفظ نسخة آمنة من `.env`. لا يمكن استعادة `ENCRYPTION_KEY` إذا فقدته. تستخدم الخدمة HTTP على منفذ المضيف 80. جرّبها في بيئة موثوقة وأعدّ [HTTPS](docs/deployment.md#reverse-proxy) قبل إتاحتها للخارج.

**اختر مساراً واحداً** ثم [أرسل أول طلب](#إرسال-أول-طلب). نفّذ الأوامر في جلسة Bash نفسها من جذر المستودع.

### تجربة محلية

لا تحتاج إلى حساب لدى مزوّد. نفّذ الأوامر مرة واحدة بعد التثبيت الجديد لتوليد مفتاح تجريبي عبر OpenSSL يقتصر على `mock-gpt4` و`mock-sonnet`. تمر الطلبات عبر البوابة دون استدعاء خدمة مدفوعة.

<div dir="ltr">

```bash
export CROSSLINK_MODEL=mock-gpt4
demo_token=$(openssl rand -hex 24) &&
export CROSSLINK_API_KEY="cl-demo-$demo_token" &&
printf '\nDEMO_ENABLED=true\nDEMO_API_KEY=%s\n' "$CROSSLINK_API_KEY" >> .env &&
docker compose --env-file .env -f deployments/docker-compose.prod.yaml up -d --wait
```

</div>

إذا كانت هذه الإعدادات موجودة في `.env` فاستخدم قيمها دون تكرارها. بعد التشغيل [أرسل طلباً](#إرسال-أول-طلب) أو افتح [صفحة التجربة](http://localhost/demo).

### ربط نموذج حقيقي

1. افتح **Providers** في [لوحة التحكم](http://localhost).
2. أضف مزوّداً أو عدّل إعداداته. لاستخدام DeepSeek اختر `OpenAI Compatible` وأدخل `https://api.deepseek.com/v1` ومفتاح المزوّد ثم فعّله.
3. أضف نموذجاً لدى المزوّد. أدخل `team-chat` في **Model Name** ليستخدمه تطبيقك، وفي **Provider Model** أدخل معرّف نموذج متاح لحسابك مثل `deepseek-chat`. احفظ النموذج وفعّله.
4. أنشئ مفتاح البوابة وانسخه من **API Keys**. إذا قيّدت الصلاحيات، اسمح باستخدام `team-chat` وOpenAI. أضف Anthropic لتجربة المكتبتين.

<details>
<summary>عرض نموذج إعداد الربط</summary>

![عرض نموذج إعداد الربط](imgs/Provider.png)

</details>

الصق **مفتاح البوابة** عند الطلب. لن يظهر النص أثناء الإدخال. احتفظ بمفتاح المزوّد في لوحة التحكم فقط. قد تترتب رسوم على الطلبات الفعلية.

<div dir="ltr">

```bash
export CROSSLINK_MODEL=team-chat
export CROSSLINK_API_KEY
read -rs -p 'CrossLink API key: ' CROSSLINK_API_KEY && echo
```

</div>

### إرسال أول طلب

<div dir="ltr">

```bash
curl -sS http://localhost/v1/chat/completions \
  -H "Authorization: Bearer $CROSSLINK_API_KEY" \
  -H 'Content-Type: application/json' \
  --data-binary @- <<JSON
{
  "model": "$CROSSLINK_MODEL",
  "messages": [{"role": "user", "content": "Hello!"}]
}
JSON
```

</div>

ابحث عن الرد في `choices[0].message.content`. هذا هو النص الافتراضي في التجربة المحلية.

<div dir="ltr">

```text
[Mock] Model: mock-gpt4. Received 1 messages. This is a simulated response.
```

</div>

<details>
<summary>حل مشكلات الطلب الأول</summary>

- **تعذّر الاتصال** — تحقق من المنفذ 80 ومن حالة الخدمات والسجلات أدناه ثم أعد طلب `/health`.
- **401 أو 403** — راجع مفتاح البوابة في الجلسة الحالية وصلاحيات النموذج والبروتوكول.
- **خطأ في النموذج أو المزوّد** — طابق `CROSSLINK_MODEL` مع الاسم المعلن للتطبيق ثم تحقق من معرّف النموذج والمفتاح والحصة لدى المزوّد.
- **تعذّر الدخول** — قيمة `ADMIN_PASSWORD` للتهيئة فقط. بعد التغيير تعتمد البوابة على قاعدة البيانات ولا يؤدي تعديل `.env` إلى إعادة تعيين كلمة المرور.
- **413 عند إرسال طلب كبير** — واجهة النموذج (`/v1/`) تقبل حتى 10 MB لكل طلب، والنقاط الأخرى 50 MB. إذا لم يظهر 413 في لوحة التحكم إطلاقاً فقد رفضه وكيل عكسي قبل البوابة: اضبط `client_max_body_size` لديه على قيمة لا تقل عن حد البوابة (الافتراضي في nginx هو 1 MB).

<div dir="ltr">

```bash
docker compose --env-file .env -f deployments/docker-compose.prod.yaml ps
docker compose --env-file .env -f deployments/docker-compose.prod.yaml logs --tail=80 gateway
```

</div>

</details>

## نقل التطبيقات

يستخدم المثالان متغيرات البيئة السابقة. جرّب طلب النموذج `team-chat` المرتبط بـ DeepSeek من كل مكتبة لمشاهدة تحويل البروتوكولات.

| API | `base_url` | HTTP |
|---|---|---|
| OpenAI Chat Completions | `http://localhost/v1` | `POST /v1/chat/completions` |
| OpenAI Responses | `http://localhost/v1` | `POST /v1/responses` |
| Anthropic Messages | `http://localhost` | `POST /v1/messages` |

<details>
<summary>OpenAI · Python</summary>

<div dir="ltr">

```bash
python -m pip install openai
```

</div>

<div dir="ltr">

```python
import os
from openai import OpenAI

client = OpenAI(base_url="http://localhost/v1", api_key=os.environ["CROSSLINK_API_KEY"])
response = client.chat.completions.create(
    model=os.environ["CROSSLINK_MODEL"],
    messages=[{"role": "user", "content": "Hello!"}],
)
print(response.choices[0].message.content)
```

</div>

</details>

<details>
<summary>Anthropic · Python</summary>

<div dir="ltr">

```bash
python -m pip install anthropic
```

</div>

<div dir="ltr">

```python
import os
from anthropic import Anthropic

client = Anthropic(base_url="http://localhost", api_key=os.environ["CROSSLINK_API_KEY"])
response = client.messages.create(
    model=os.environ["CROSSLINK_MODEL"],
    max_tokens=256,
    messages=[{"role": "user", "content": "Hello!"}],
)
print(response.content[0].text)
```

</div>

</details>

لنقل تطبيق قائم، اربط أسماء نماذجه أولاً. يمكنك استيراد المفاتيح الحالية على دفعات تصل إلى 100 مفتاح وتقييدها بالنموذج والبروتوكول. غيّر `base_url` في تطبيق واحد وتحقق من نجاح الطلب قبل نقل بقية التطبيقات.

## توافق عملاء الذكاء الاصطناعي

**اجتاز العملاء الـ 13 جميعاً اختبارات التوافق.**

تشمل «البروتوكولات الثلاثة» في الجدول OpenAI Chat Completions وOpenAI Responses وAnthropic Messages.

| الرقم | العميل | النوع | البروتوكولات | النتيجة |
|---:|---|---|---|:---:|
| 1 | Codex | أداة تطوير | بروتوكول OpenAI | اجتاز |
| 2 | Claude Code | واجهة سطر الأوامر | Anthropic | اجتاز |
| 3 | OpenClaw | مساعد شخصي ذكي | البروتوكولات الثلاثة | اجتاز |
| 4 | OpenCode | واجهة سطر الأوامر | البروتوكولات الثلاثة | اجتاز |
| 5 | AnythingLLM | عميل RAG | متوافق مع OpenAI | اجتاز |
| 6 | ZCode | تطبيق عميل | البروتوكولات الثلاثة | اجتاز |
| 7 | WorkBuddy | تطبيق عميل | متوافق مع OpenAI | اجتاز |
| 8 | Trae | بيئة تطوير ذكية | البروتوكولات الثلاثة | اجتاز |
| 9 | OpenDesign | تطبيق عميل | OpenAI + Anthropic | اجتاز |
| 10 | AutoClaw | تطبيق عميل | البروتوكولات الثلاثة | اجتاز |
| 11 | Cherry Studio | واجهة رسومية عامة للذكاء الاصطناعي | البروتوكولات الثلاثة | اجتاز |
| 12 | Dify | منصة لتنسيق تطبيقات الذكاء الاصطناعي | متوافق مع OpenAI | اجتاز |
| 13 | n8n | منصة لتنسيق سير العمل | البروتوكولات الثلاثة | اجتاز |

## المزيد عن CrossLink

- [التوجيه والتحويل عند التعطّل](docs/routing-and-failover.md) · قارن استراتيجيات التوزيع حسب الوزن والدور والسرعة والتكلفة وتتبع التحويل عبر `x-crosslink-fallback-*`.
- [ربط النماذج](docs/model-mapping.md) · تغيير المزوّد مع الاحتفاظ باسم النموذج في التطبيق.
- [بوابة MCP](docs/mcp-gateway.md) · تسجيل الخوادم واكتشاف الأدوات والصلاحيات والتدقيق.
- [مرجع API](docs/api-reference.md) · صيغ الطلبات والأخطاء و[مواصفة OpenAPI المحلية](http://localhost/openapi.json).
- [النشر](docs/deployment.md) · التثبيت اليدوي والمرايا والبناء من المصدر باستخدام Go 1.26.2 أو أحدث وتشفير GM والتوسع. راجع [البنية](docs/architecture.md) و[سجل التغييرات](CHANGELOG.md).

<details>
<summary>عرض لوحة MCP ومخطط البنية</summary>

![MCP](imgs/MCP.png)

![CrossLink](imgs/Architecture.png)

</details>

## الأداء

على خادم بنواتين افتراضيتين وذاكرة 1.6 GB، بلغ معدل النجاح بعد ضبط Nginx **100% مع 3,000 مستخدم متزامن للبث** و97.9% مع 5,000. تقيس هذه الأعداد التزامن، لا عدد الطلبات في الثانية.

<details>
<summary>عرض الإعدادات وذروة استهلاك الموارد</summary>

قياسات من نشر حقيقي (2026-12؛ جهاز سحابي بمعالجين vCPU وذاكرة 1.6GB يشغّل
حزمة Docker Compose الكاملة — البوابة، nginx، PostgreSQL، Redis):

**الإعداد المرجعي** (nginx بـ `worker_connections=1024`):

| مستخدمو التدفق المتزامن | النجاح | ذروة موارد البوابة |
|---|---|---|
| 500 | 100% | — |
| 800 | 100% | 65% من نواة واحدة / 140MiB |
| 1000 | 98.7% | السقف: عدد اتصالات nginx |

**بعد ضبط nginx** (`worker_connections=16384` + `backlog=8192`، حد البوابة 20000):

| مستخدمو التدفق المتزامن | النجاح | ذروة موارد البوابة |
|---|---|---|
| 2000 | 100% | — |
| 3000 | 100% | 95% من نواة واحدة / 306MiB |
| 5000 | 97.9% | السقف: طبقة المصادقة (استعلامات Redis/DB) |

</details>

## الترقية

سكربت واحد يحدّث تثبيتاً قائماً: ينسخ الإعدادات احتياطياً قبل أي تغيير في
الخلفية، ويبدّل الصورة، وينتظر فحص الصحة، ويعيد الإصدار السابق تلقائياً إذا لم
يبدأ الإصدار الجديد:

<div dir="ltr">

| الأمر | الوظيفة |
|---|---|
| `bash scripts/upgrade.sh --check` | هل يوجد commit أحدث؟ (دون أي تغيير) |
| `bash scripts/upgrade.sh --status` | ما المثبّت الآن |
| `bash scripts/upgrade.sh` | الواجهة + الخلفية |
| `bash scripts/upgrade.sh --frontend` | الواجهة فقط |
| `bash scripts/upgrade.sh --backend` | الخلفية فقط |
| `bash scripts/upgrade.sh --rollback` | العودة إلى الإصدار السابق |
| `bash scripts/upgrade.sh --recover-env` | إعادة بناء ملف `.env` التالف |

</div>

<details>
<summary>رموز الخروج والنسخ الاحتياطي والتراجع</summary>

- **تحقّق أولاً:** يقارن `--check` الـ commit المُشغَّل بأحدث commit في المستودع
  خلال ثانية تقريباً دون بناء أي شيء. رموز الخروج: `0` محدّث، `10` يوجد تحديث،
  `2` تعذّر التحديد.
- **يجلب الكود بنفسه.** البناء المحلي يجمّع ما هو على القرص، لذا إذا كان الكود
  أقدم من المستودع يُقدّم السكربت الفرع إلى الـ commit الجديد أولاً — دون `git pull`
  يدوي. تقديم سريع فقط، وعلى نسخة نظيفة فقط: إن كانت لديك تعديلات محلية أو commits
  خاصة بك أو HEAD منفصل، يتوقف (رمز `3`) ويتركها لك. وإذا فشلت الترقية وأُعيدت الصورة
  السابقة، يُعاد الكود أيضاً. استخدم `CROSSLINK_NO_FETCH=1` لإبقاء النسخة كما هي.
- **لا يتغيّر شيء آخر.** الترقية تستبدل الصور فقط — كلمات المرور ومفاتيح API
  وملف `.env` وأحجام البيانات تبقى كما هي.
- **`ADMIN_PASSWORD` هي كلمة المرور الأولية فقط.** بعد تغييرها من لوحة التحكم
  تصبح قاعدة البيانات هي المرجع الوحيد.
- **يُفحص `.env` أولاً.** هو الملف الوحيد الذي لا يمكن إعادة إنشائه (بدون
  `ENCRYPTION_KEY` لا فك تشفير للمفاتيح المحفوظة)، لذا يتحقق كل أمر من اكتماله
  ومن صحة المفتاح، ويرفض التنفيذ دون أي تغيير إن كان تالفاً. لاستعادته:
  `--recover-env` يعيد بناءه من الحاوية التي تعمل.
- **النسخ الاحتياطي** يُكتب في `backups/` قبل تبديل الخلفية (يُحتفظ بأحدث خمسة)،
  لأن الإصدار الجديد قد ينفّذ ترحيلات لقاعدة البيانات عند البدء. يحتوي على بنية
  كل الجداول وبيانات جداول الإعدادات فقط، دون بيانات الجداول الكبيرة مثل
  `usage_logs` — لذا لا يتأثر وقته وحجمه بحجم قاعدة البيانات. للنسخ الكامل:
  `CROSSLINK_BACKUP_MODE=full`.
- **تثبيت واحد لكل خادم.** تثبيتان يتشاركان أسماء الصور؛ يكتشف السكربت ذلك ويرفض.

على شبكات الصين، يُبنى بالـ Dockerfile الخاص بالصين افتراضياً (مرايا Go/npm
مُهيّأة مسبقاً)؛ استخدم `CROSSLINK_CN=0` للاختيار العادي.

كما يتضمن المستودع: إعداد Nginx جاهزاً للإنتاج (TLS، ترويسات أمان، تدفق SSE) في
`deployments/nginx/`، و Caddyfile لـ HTTPS تلقائي، ووحدة systemd، ونشر GM مخصّص
(SM2/SM3/SM4) مع GmSSL/Nginx + TLCP في `deployments/gm/`.

→ طالع [النشر](docs/deployment.md) لكل الخيارات وملاحظات التوسّع متعدد النسخ.

</details>

## خارطة الطريق

- [ ] قواعد تنبيه حواجز المزوّدين (Enterprise) — قيد التنفيذ
- [ ] توسيع منظومة محرّكات الحواجز (مصنّفات ML)
- [ ] ميزانيات وتدقيق متعدد الفرق (Enterprise)
- [ ] تصدير/استيراد حزمة إعدادات بين النسخ (CLI) — ترحيل كامل لمجموعة
  المزوّدين/النماذج/القواعد بين نسخ CrossLink

لديك طلب؟ افتح [نقاشاً](https://github.com/HotRiceNoodles/CrossLink/discussions) أو
[طلب ميزة](https://github.com/HotRiceNoodles/CrossLink/issues/new/choose).

---

## المجتمع والدعم

- 💬 **الأسئلة والأفكار** — [GitHub Discussions](https://github.com/HotRiceNoodles/CrossLink/discussions)
- 🐛 **تقارير الأخطاء** — [افتح issue](https://github.com/HotRiceNoodles/CrossLink/issues/new/choose) (استخدم قالب bug-report)
- 🔒 **بلاغات الأمان** — طالع [SECURITY.md](SECURITY.md) للإفصاح الخاص
- ⭐ **يعجبك المشروع؟** امنحه نجمة — يساعد الآخرين على اكتشاف CrossLink.

---

## المساهمة

نرحّب بمساهمات بكل الأحجام — إصلاحات أخطاء، ميزات، توثيق، أو أفكار.

1. اعمل Fork للمستودع
2. أنشئ فرع ميزة (`git checkout -b feature/my-feature`)
3. التزم تغييراتك (`git commit -m 'Add some feature'`)
4. ادفع للفرع (`git push origin feature/my-feature`)
5. افتح Pull Request

طالع [CONTRIBUTING.md](CONTRIBUTING.md) للإرشادات المفصّلة.

### التطوير

<div dir="ltr">

```bash
make build          # بناء الملف التنفيذي (bin/crosslink)
make run            # تشغيل الخادم
make test           # تشغيل كل الاختبارات
make lint           # تشغيل golangci-lint
make clean          # إزالة نتاجات البناء
```

</div>

## المساهمون

شكراً لكل من ساهم في CrossLink!

<p align="center">
  <a href="https://github.com/HotRiceNoodles"><img src="https://github.com/HotRiceNoodles.png" width="80px" alt="HotRiceNoodles" style="border-radius:50%"/></a>
  &nbsp;&nbsp;
  <a href="https://github.com/jinghunsanzu"><img src="https://github.com/jinghunsanzu.png" width="80px" alt="jinghunsanzu" style="border-radius:50%"/></a>
  &nbsp;&nbsp;
  <a href="https://github.com/ahfkfdkhdkfka-afk"><img src="https://github.com/ahfkfdkhdkfka-afk.png" width="80px" alt="ahfkfdkhdkfka-afk" style="border-radius:50%"/></a>
  &nbsp;&nbsp;
  <a href="https://github.com/OldHunter0"><img src="https://github.com/OldHunter0.png" width="80px" alt="OldHunter0" style="border-radius:50%"/></a>
</p>

---

## الرعاة

نشكر **[GEEKHONER](https://geekhoner.com/)** على رعاية مشروع CrossLink.

---

## تاريخ النجوم

<p align="center">
  <a href="https://star-history.com/#HotRiceNoodles/CrossLink&Date">
    <picture>
      <source media="(prefers-color-scheme: dark)" srcset="https://api.star-history.com/svg?repos=HotRiceNoodles/CrossLink&type=Date&color=orange" />
      <img alt="Star History Chart" src="https://api.star-history.com/svg?repos=HotRiceNoodles/CrossLink&type=Date&color=orange" width="720" />
    </picture>
  </a>
</p>

---

## الأمان

طالع [SECURITY.md](SECURITY.md) لسياسة الأمان وتعليمات الإبلاغ عن الثغرات.

---

## الترخيص

[Apache License 2.0](LICENSE)

</div>
