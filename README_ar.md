<div align="center">

<img src="imgs/CrossLinkBanner.png" alt="CrossLink Banner">

<br/>

<img src="https://img.shields.io/badge/Go-1.22+-00ADD8?style=for-the-badge&logo=go" alt="Go Version">
<img src="https://goreportcard.com/badge/github.com/HotRiceNoodles/CrossLink?style=for-the-badge" alt="Go Report Card">
<img src="https://img.shields.io/badge/License-Apache%202.0-blue?style=for-the-badge" alt="License">
<img src="https://img.shields.io/badge/PRs-Welcome-brightgreen?style=for-the-badge" alt="PRs Welcome">

<br/>

<img src="https://img.shields.io/github/stars/HotRiceNoodles/CrossLink?style=for-the-badge" alt="Stars">
<img src="https://github.com/HotRiceNoodles/CrossLink/actions/workflows/ci.yml/badge.svg?style=for-the-badge" alt="CI">
<img src="https://img.shields.io/github/v/release/HotRiceNoodles/CrossLink?style=for-the-badge" alt="Latest Release">
<img src="https://img.shields.io/github/discussions/HotRiceNoodles/CrossLink?style=for-the-badge" alt="Discussions">

<br/>
<br/>

# CrossLink

### بوابة واحدة. كل النماذج. صفر قيد.

**بوابة واجهة برمجة تطبيقات متوافقة مع OpenAI و Anthropic**

[English](README.md) | [中文](README_zh.md) | [العربية](README_ar.md) | [한국어](README_ko.md)

وكيل (Proxy) موحّد بترجمة حقيقية ثنائية الاتجاه بين البروتوكولات، و failover
يصنّف الأخطاء، وبوابة MCP بتحكم وصول لكل أداة، وحواجز وقائية (guardrails) قابلة
للإضافة، ولوحة تحكم مدمجة — لـ OpenAI و Anthropic و Azure و DeepSeek و Qwen و
Ollama وأي مزوّد متوافق مع OpenAI.

[البدء السريع](#البدء-السريع) · [الترحيل في دقائق](#الترحيل-في-دقائق) · [لماذا CrossLink؟](#لماذا-crosslink) · [أبرز المزايا](#أبرز-المزايا) · [الأداء](#الأداء) · [التوثيق](docs/README.md)

</div>

---

<div dir="rtl">

## البدء السريع

### أمر واحد يُشغّل البوابة كاملة (Docker Compose)

```bash
git clone https://github.com/HotRiceNoodles/CrossLink.git
cd CrossLink
bash scripts/install.sh
```

يقوم السكربت بفحوص البيئة، وبناء/سحب الصور، والتهيئة الأولى لمرة واحدة، ثم يشغّل
البوابة ولوحة التحكم و PostgreSQL و Redis. عند انتهائه تكون كل الخدمات متاحة من
نقطة دخول واحدة: `http://localhost` (المنفذ 80).

**المتطلبات المسبقة:** Docker و Docker Compose (للمستخدمين غير الجذر: `sudo
usermod -aG docker $USER` ثم أعد تسجيل الدخول، أو اسبق الأوامر بـ `sudo`)، **أو**
Go 1.22+ للبناء من المصدر. لا تحتاج PostgreSQL 14+ و Redis 7+ إلا عند التشغيل
خارج Compose.

> **دعم قواعد البيانات:** PostgreSQL 14+ و KingbaseES خلفيات من الدرجة الأولى
> بهجرات كاملة. أما MySQL و SQLite فـ**تجريبيان** — تتوقف مجموعات هجراتهما عند
> المخطط الأولي وتصلحان للتقييم فقط.

> **لا تملك مفتاح مزوّد بعد؟** فعّل الوضع التجريبي بلا تكلفة (مزوّدات وهمية +
> مفتاح تجريبي يشغّل صفحة `/demo` العامة) — طالع [الوضع التجريبي](#الوضع-التجريبي).

<p align="center">
  <img src="imgs/Dashboard.png" alt="نظرة عامة على لوحة التحكم" width="720">
</p>
<p align="center"><em>لوحة التحكم: حجم الطلبات والتكلفة واستخدام التوكنات والكمون ومعدل الخطأ وتوزيع النماذج بنظرة واحدة.</em></p>

### أرسل أول طلب

أنشئ مفتاح API عبر لوحة التحكم (`http://localhost`)، ثم أرسل أول طلب:

```bash
curl http://localhost/v1/chat/completions \
  -H "Authorization: Bearer cl-your-api-key" \
  -H "Content-Type: application/json" \
  -d '{
    "model": "deepseek-chat",
    "messages": [{"role": "user", "content": "Hello!"}]
  }'
```

**OpenAI SDK (Python)**

```python
from openai import OpenAI

client = OpenAI(
    base_url="http://localhost/v1",
    api_key="cl-your-api-key"
)

response = client.chat.completions.create(
    model="deepseek-chat",
    messages=[{"role": "user", "content": "Hello!"}]
)
print(response.choices[0].message.content)
```

**Anthropic SDK (Python)** — لاحظ استخدام `deepseek-chat` على نقطة نهاية
Anthropic: تقوم CrossLink بالترجمة خلف الكواليس (Anthropic → OpenAI → DeepSeek).

```python
import anthropic

client = anthropic.Anthropic(
    base_url="http://localhost",
    api_key="cl-your-api-key"
)

message = client.messages.create(
    model="deepseek-chat",
    max_tokens=1024,
    messages=[{"role": "user", "content": "Hello!"}]
)
print(message.content[0].text)
```

**Claude Code** — وجّه الواجهة السطرية إلى CrossLink بمتغيّري بيئة، فيتحدث كل
نموذج مُوجَّه ببروتوكول Anthropic. لا حاجة لحساب Anthropic: نماذج DeepSeek و Qwen
و Ollama و OpenAI تجيب `/v1/messages` كما تفعل نماذج Claude الأصلية.

```bash
export ANTHROPIC_BASE_URL=http://localhost
export ANTHROPIC_AUTH_TOKEN=cl-your-api-key
claude
```

### طرق بدء أخرى

<details>
<summary><b>تثبيت Docker Compose يدوياً</b> — الخطوات الثلاث التي يقوم بها السكربت</summary>

تهيئة لمرة واحدة عبر `crosslink init` تُولّد كل الأسرار (كلمة مرور المشرف، سرّ JWT،
مفتاح التشفير، مفتاح مصادقة البوابة) في ملف `.env` تقرأه ملفات Compose — ترفض
البوابة الإقلاع باعتمادات افتراضية، فلا تتخطى هذه الخطوة:

```bash
# 1. بناء صورة البوابة
docker build -f deployments/docker/Dockerfile -t crosslink:local .

# 2. تهيئة لمرة واحدة: تفاعلية؛ تكتب .env وتطبع الأسرار المُولّدة.
docker run --rm -it -v "$(pwd)":/host crosslink:local init -out /host/.env

# 3. تشغيل كل شيء (يبني الواجهة الأمامية في أول تشغيل)
docker compose --env-file .env -f deployments/docker-compose.prod.yaml up -d
```

انسخ `.env` احتياطياً: يحتوي مفتاح التشفير الرئيسي وهو **غير قابل للاسترداد عند
فقدانه**.

</details>

<details>
<summary><b>شبكة الصين</b> — استنساخ عبر مُسرّع و Dockerfiles صينية</summary>

استنسخ عبر مُسرّع
(`git clone https://gh-proxy.com/https://github.com/HotRiceNoodles/CrossLink.git`)
وابنِ باستخدام Dockerfiles النسخة الصينية (مرايا Go/npm مُهيّأة مسبقاً):

```bash
docker build -f deployments/docker/Dockerfile.cn -t crosslink:local .
# ثم الخطوتان 2 و 3 كما أعلاه، مع Dockerfile الواجهة الصينية في الخطوة 3:
export FRONTEND_DOCKERFILE=deployments/docker/Dockerfile.frontend.cn
docker compose --env-file .env -f deployments/docker-compose.prod.yaml up -d
```

إذا انتهت مهلة سحب الصور الأساسية (`golang` و `node` و `postgres` ...)، فاضبط
مرآة registry في `/etc/docker/daemon.json` أولاً. الملاحظات الكاملة في
[النشر](docs/deployment.md).

</details>

<a id="الوضع-التجريبي"></a>
<details>
<summary><b>الوضع التجريبي</b> — جرّب CrossLink دون أي إنفاق upstream</summary>

مزوّدات وهمية (النموذجان `mock-sonnet` / `mock-gpt4`) ومفتاح تجريبي مدمج يشغّلان
صفحة تجربة عامة `/demo`:

```bash
echo "DEMO_ENABLED=true" >> .env
docker compose --env-file .env -f deployments/docker-compose.prod.yaml up -d
```

يُولَّد مفتاح الـ API التجريبي تلقائياً ويُطبع في سجل الإقلاع
(`docker compose logs gateway | grep 'demo api key'`)؛ واضبط `DEMO_API_KEY`
في `.env` لتثبيت قيمتك الخاصة.

</details>

<details>
<summary><b>بدء سريع للمطوّرين</b> — بناء من نسخة المستودع مباشرة</summary>

نسخة التطوير تُبنى مباشرة من المستودع دون `.env` — لكن البوابة تظل تتطلب
اعتمادات حقيقية عبر البيئة (طالع أعلاه):

```bash
docker compose -f deployments/docker-compose.dev.yaml up --build
```

</details>

<details>
<summary><b>البناء من المصدر</b></summary>

```bash
git clone https://github.com/HotRiceNoodles/CrossLink.git
cd CrossLink
cp configs/config.example.yaml configs/config.yaml
# عدّل config.yaml بإعدادات قاعدة البيانات و Redis
make build
./bin/crosslink
```

عند التشغيل من المصدر، تستمع البوابة على `:8080` — استبدل العنوان في الأمثلة
أعلاه بـ `http://localhost:8080`.

</details>

---

## الترحيل في دقائق

الانتقال إلى بوابة يعني عادة إعادة إصدار المفاتيح وتعديل إعدادات كل عميل.
CrossLink لا تفعل ذلك:

- **استورد مفاتيحك الحالية كما هي** — الصق مفاتيح OpenAI / Anthropic / Gemini /
  Azure الحالية في لوحة التحكم (استيراد دفعي، حتى 100 مفتاح في المرة الواحدة)؛
  تبقى سلاسل المفاتيح متطابقة بايتاً ببايت، دون إعادة إصدار أو تدوير قسري
- **العميل يغيّر سطراً واحداً** — وجّه `base_url` إلى CrossLink وانتهى الأمر
- **قابل لإعادة التشغيل بالتصميم** — كشف التكرار يشمل المفاتيح النشطة والمعطّلة
  والمُدوّرة، فإعادة تشغيل معالج الاستيراد لا تُحدث فوضى أبداً
- **أبطِل المفاتيح القديمة وقتما تشاء** — كل مفتاح مستورد يتذكر مزوّده، فبعد
  الانتقال تعرف بالضبط أي مفتاح في المنصة القديمة يجب إبطاله؛ والمفاتيح المستوردة
  لا تُدوَّر قسرياً في تلك الأثناء
- **صلاحيات محدودة منذ اليوم الأول** — قوائم سماح نماذج اختيارية لكل مفتاح
  وتقييد بروتوكول (OpenAI فقط / Anthropic فقط) يُطبَّقان أثناء الاستيراد، فلا يحمل
  المفتاح المستورد صلاحيات زائدة أبداً

سواء كنت قادماً من إعداد بمفاتيح مباشرة أو من بوابة أخرى، فالمسار واحد: انقل
مفاتيح المزوّدين دون تغيير، بدّل `base_url` لدى العميل، ونظّف المنصة القديمة وقتما
يناسبك.

---

## لماذا CrossLink؟

لكل مزوّد نماذج لغوية (LLM) صيغة API مختلفة، وآلية مصادقة مختلفة، ومجموعة ميزات
مختلفة. تعديل كودك ليتوافق مع كل واحد منها مُملّ، عرضة للأخطاء، ويُقيّدك لدى المزوّد.

CrossLink هو **محوّل عام** بين تطبيقك وأي مزوّد نماذج لغوية:

- **نقطة نهاية واحدة** — يتحدث كودك إلى واجهة واحدة بصيغة OpenAI أو Anthropic
- **أي مزوّد** — تُوجَّه الطلبات إلى OpenAI أو Anthropic أو Azure أو DeepSeek أو Qwen أو
  Ollama أو أي خدمة متوافقة مع OpenAI
- **ترجمة ثنائية الاتجاه حقيقية** — تحويل كامل لتدفق SSE بين OpenAI و Anthropic و
  Responses API، يشمل استدعاء الأدوات (tool use) والتفكير الممتد (extended thinking)
- **مرونة قائمة على التصنيف** — Failover ليس إعادة محاولة عمياء. تُصنَّف الأخطاء إلى
  دائمة (حصة/فوترة — ضربة واحدة وفتحة طويلة) أو عابرة (حد المعدل — قائمة على عتبة)،
  فتذهب إعادة المحاولة حيث يمكنها أن تنجح فعلاً
- **توجيه قابل للملاحظة** — كل استجابة تحمل ترويسات `x-crosslink-fallback-*`، وواجهة
  إحصاءات تُظهر التوزيع الفعلي مقابل المُهيّأ لترى الانحراف

**حالات الاستخدام النموذجية:**

- توحيد مزوّدين عديدين خلف نقطة دخول واحدة ومجموعة اعتمادات واحدة للعميل
- تشغيل عملاء ببروتوكول Anthropic (Claude Code، حزم Anthropic SDK) على أي نموذج —
  بما فيها النماذج غير التابعة لـ Anthropic
- الانتقال من مفاتيح مباشرة أو بوابة قائمة دون لمس العملاء
  ([الترحيل في دقائق](#الترحيل-في-دقائق))
- مركزية الوصول إلى أدوات MCP مع تحكم وصول لكل أداة وسجلات تدقيق
- نشر معزول بالكامل / بيئات 信创 (تشفير وطني صيني، دون اعتماد على captcha أو
  تتبّع خارجي)

**المقارنة مع بوابة نموذجية متوافقة مع OpenAI:**

| | CrossLink | البوابات النموذجية |
|---|---|---|
| ترجمة التدفق OpenAI ↔ Anthropic ↔ Responses | ✅ كل الاتجاهات، آلة حالة | صيغة OpenAI دخولاً وخروجاً فقط |
| Failover | مصنّف الأخطاء + قواطع دوائر | إعادة محاولة عمياء / حسب أكواد HTTP |
| بوابة MCP بتحكم لكل أداة | ✅ | نادر |
| الترحيل بالمفاتيح الحالية | ✅ استيراد كما هي، العميل يغيّر `base_url` فقط | إعادة إصدار مفاتيح البوابة |
| تشفير وطني صيني (SM2/SM3/SM4) + عزل | ✅ يشمل HMAC-SM3 JWT | — |
| لوحة تحكم + Playground مدمجان | ✅ | متفاوت |

---

## أبرز المزايا

- **ترجمة تدفق ثنائية الاتجاه** — OpenAI ↔ Anthropic ↔ Responses API في الاتجاهات
  الثلاثة، عبر آلة حالة حقيقية (لا إعادة كتابة على مستوى الطلب). تتعامل مع كتل التفكير،
  ووسائط الأدوات بـ JSON الجزئي، وعدّ التوكنات أثناء التدفق. → [البنية](docs/architecture.md)
- **ترحيل بلا تغيير مفاتيح** — استورد مفاتيح المزوّدين الحالية دون تعديل؛ العميل يبدّل
  `base_url` فقط. → [الترحيل في دقائق](#الترحيل-في-دقائق)
- **Failover مصنّف للأخطاء** — جدول قواعد في قاعدة البيانات يميّز الأخطاء الدائمة عن
  العابرة؛ فحص half-open أحادي (single-flight) يمنع الاندفاع عند عودة مزوّد غير مستقر.
  → [التوجيه و Failover](docs/routing-and-failover.md)
- **بوابة MCP بتحكم وصول لكل أداة** — تجريد نقل، واكتشاف أدوات مع تخزين مؤقت
  singleflight، وبيانات اعتماد مُشفّرة، وقوائم سماح/منع لكل مفتاح أو فريق أو دور.
  → [بوابة MCP](docs/mcp-gateway.md)
- **حواجز وقائية كسجلّ إضافات** — أضف أي محرّك (تعبيرات منتظمة، API خارجي، ML مستقبلاً)
  عبر `RegisterEngine`. الإجراءات: block / log / mask. إعداد لكل نموذج، fail-open أو
  fail-closed. → [البنية](docs/architecture.md)
- **شفافية التوجيه وعدّادات ذاتية الاستشفاء** — ترويسات `x-crosslink-fallback-*`،
  وواجهة توزيع التوجيه، وحدود تزامن/RPM لكل (مزوّد، نموذج) عبر Redis Lua مع نبضة
  TTL — عملية تحطّمة لا يمكنها ترك مزوّد عالقاً في حالة "مشغول".
- **تشفير صيني وطني (GM) وجاهز للعزل** — وضع SM2/SM3/SM4 (يشمل توقيع JWT بـ HMAC-SM3)
  و CAPTCHA منزلق مُستضاف ذاتياً. بلا اعتماد على reCAPTCHA/hCaptcha — يُنشر دون اتصال
  بالكامل لتوافق 信创 (الابتكار التكنولوجي المحلي الصيني). → [النشر](docs/deployment.md)
- **نواة مفتوحة المصدر سخيّة** — إصدار Community (Apache 2.0) يضم 47 إجراءً يشمل MCP
  و RBAC وإحصاءات التوجيه وقواعد الأخطاء، وإدارة قواعد الحواجز (كلمات مفتاحية / طول /
  كشف بيانات الاعتماد)، و Playground التفاعلي، وقوالب الأوامر، ورموز PAT محددة النطاق.
  Pro يضيف إدارة الأسرار وتنبيهات الحواجز وإعادة تشغيل التصحيح و DataLens ودرع الوكيل؛
  Enterprise يضيف متعدد المؤسسات والتدقيق وإدارة الميزانيات.

---

## الأداء

قياسات من نشر حقيقي (2026-12؛ جهاز سحابي بمعالجين vCPU وذاكرة 1.6GB يشغّل
حزمة Docker Compose الكاملة — البوابة، nginx، PostgreSQL، Redis):

**الإعداد الافتراضي** (nginx بـ `worker_connections=1024`):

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

\* أرقام الكمون عند المستويات العالية تتضمن أداة التحميل نفسها (آلاف
الخيوط عبر الإنترنت العام) — تعامل معها كنسبيّة فقط.

---

## الميزات

### البوابة الأساسية

- **بروتوكول مزدوج** — `/v1/chat/completions` (OpenAI) و `/v1/messages` (Anthropic) مع
  ترجمة ثنائية الاتجاه تلقائية، تشمل التدفق
- **متعدد المزوّدين** — OpenAI و Anthropic و Azure OpenAI و DeepSeek و Qwen و Moonshot و
  Ollama وأي مزوّد متوافق مع OpenAI
- **توجيه ذكي** — 6 استراتيجيات: عشوائي موزون، دوروربين، أقل كمون، أقل تكلفة، أقل ازدحام،
  ونشر الكناري
- **Failover تلقائي** — سلاسل تراجع متعددة المزوّدين مع قواطع دوائر، وسياسات إعادة محاولة
  قابلة للإعداد (تراجع أسي/ثابت/خطي)، وتصنيف أخطاء
- **تخزين مؤقت للاستجابات** — تخزين عبر Redis مع TTL لكل نموذج، وضغط gzip، وعزل مفتاح
  التخزين لكل مستخدم
- **توليد الفيديو** — `POST /v1/videos` مع استعلام الحالة وتنزيل المحتوى، عبر نفس
  سلسلة التراجع المستخدمة للمحادثة
- **قوالب الأوامر (Prompt)** — كتالوج قوالب يُدار عبر `/admin/api/templates`؛ يكتشفه
  حاملو المفاتيح عبر `GET /v1/templates` (بيانات وصفية + أمثلة curl جاهزة)

<p align="center">
  <img src="imgs/Provider.png" alt="إعداد المزوّدين والنماذج" width="720">
</p>
<p align="center"><em>إعداد المزوّدين والنماذج: الوزن والأولوية والتسعير واستراتيجية التوجيه لكل نموذج.</em></p>

### الأمان والتحكم

- **تحديد المعدل** — حدود RPM/TPM لكل مفتاح مع تحكم تزامن عام (2000)
- **RBAC** — تحكم وصول قائم على الأدوار للمزوّدين والنماذج ومفاتيح API و MCP
- **إنفاذ الميزانيات** — حدود ميزانية لكل مفتاح ولكل فريق تُنفَّذ عند البوابة مع قاطع
  دائرة تلقائي (وحدة تحكم إدارة الميزانيات: Enterprise)
- **حواجز وقائية** — محرّكات مدمجة (تصفية كلمات مفتاحية، طول المحتوى، كشف تسريب بيانات
  الاعتماد مع قاعدة افتراضية تُزرع تلقائياً) بالإضافة إلى سجلّ `RegisterEngine` قابل
  للإضافة؛ إجراءات block / log / mask مع إدارة CRUD وإعداد لكل نموذج
- **رموز PAT محددة النطاق** — رموز وصول شخصية لـ CI / الوصول الآلي مع واجهات قراءة فقط
  للاستخدام والميزانية والصحة
- **حماية SSRF** — حماية على مستوى الاتصال وإعادة التوجيه للطلبات الصادرة للمزوّدين
- **مرونة تشفير** — معيارية (SHA-256/RSA/AES) أو تشفير صيني وطني (SM3/SM2/SM4)

### القابلية للملاحظة

- **تحليلات الاستخدام** — استخدام التوكنات، وتتبّع التكلفة (يشمل تسعير الصور المتدرّج
  ومعاملات السعر لكل مفتاح)، ومقاييس الكمون، ومعدّلات أصابة التخزين المؤقت، وعدّادات
  التراجع/إعادة المحاولة لكل طلب
- **مقاييس Prometheus** — نقطة نهاية مقاييس مدمجة للمراقبة
- **OpenTelemetry** — دعم تتبّع موزّع
- **تسجيل منظّم** — تسجيل JSON بسياق الطلب
- **مواصفة OpenAPI مدمجة** — `/openapi.json` جاهزة للاستيراد في Postman وتوليد SDK

### بوابة MCP

- **Model Context Protocol** — نقل HTTP/SSE، واكتشاف أدوات مع تخزين مؤقت، وفحوص صحة
- **إدارة الصلاحيات** — تحكم وصول للأدوات لكل مبدأ (سماح/منع لكل مفتاح أو فريق أو دور)
- **تسجيل الاستدعاءات** — تسجيل شامل لاستدعاءات الأدوات مع تقسيم شهري وتنظيف تلقائي

<p align="center">
  <img src="imgs/MCP.png" alt="إدارة خوادم MCP" width="720">
</p>
<p align="center"><em>إدارة خوادم MCP: السجلّ بأنواع النقل (HTTP/SSE/stdio) وحالة الصحة وإعداد لكل خادم.</em></p>

### العمليات

- **لوحة تحكم Vue 3** — واجهة ويب مدمجة لإدارة المزوّدين والنماذج والمفاتيح والاستخدام و
  MCP ([CrossLink-UI-Standard](https://github.com/HotRiceNoodles/CrossLink-UI-Standard))
- **Playground للإدارة** — اختبر المحادثة والتدفق وتوليد الصور و TTS / التفريغ النصي
  والفيديو و Responses API من لوحة التحكم، عبر سلسلة التراجع الحقيقية
- **وضع تجريبي بلا تكلفة** — مزوّد وهمي اختياري + مفتاح تجريبي مدمج يشغّل صفحة تجربة
  عامة `/demo` دون أي إنفاق على المزوّدين
- **متعدد النسخ** — Redis Pub/Sub لمزامنة سجلّ المزوّدين ودوروربين موزّع
- **إيقاف سلس** — تصريف من 5 مراحل: تدفقات SSE الجارية → إيقاف HTTP → تصريف العمال →
  إلغاء goroutines الخلفية → تنظيف قاعدة البيانات
- **نشر بأمر واحد** — Docker Compose يُقوم البوابة والواجهة الأمامية و PostgreSQL و Redis
  بأمر واحد

---

## البنية

<p align="center">
  <img src="imgs/Architecture.png" alt="بنية CrossLink" width="720">
</p>

```
العميل → مصادقة/RBAC/تحديد المعدل → محلّل المسار → FallbackEngine → مهايئ المزوّد → LLM المصدر
```

طالع [البنية](docs/architecture.md) لتدفّق الطلبات، وآلة حالة المترجم، وميزانية مهلة
محرك التراجع، والإيقاف السلس من 5 مراحل.

---

## API

تُعرّض البوابة نقاط نهاية متوافقة مع OpenAI (`/v1/chat/completions` و `/v1/models`)
وأخرى متوافقة مع Anthropic (`/v1/messages`)، وتوليد فيديو على `/v1/videos`، وبوابة MCP
على `/mcp/:server`. كما تُقدَّم مواصفة OpenAPI قابلة للاستيراد على `/openapi.json` —
استوردها في Postman أو ولّد منها SDK. المرجع الكامل، بما يشمل أشكال الطلب/الاستجابة
وأكواد الأخطاء وترويسات `x-crosslink-fallback-*`، في
[docs/api-reference.md](docs/api-reference.md).

---

## الإعدادات

جميع الإعدادات في `configs/config.yaml` (طالع
[`configs/config.example.yaml`](configs/config.example.yaml) لكل المفاتيح). كل قيمة
يمكن تجاوزها بمتغيرات البيئة باستخدام البادئة `CL_` (مثل `CL_DATABASE_HOST` و
`CL_REDIS_PORT`). الأساسيات:

```yaml
database:            # PostgreSQL / KingbaseES
  host: localhost
  port: 5432
  user: crosslink
  password: crosslink
  dbname: crosslink

redis:
  host: localhost
  port: 6379

admin:
  username: admin
  password: changeme
  jwt_secret: "change-me-to-a-random-secret"

crypto:
  mode: standard    # standard (SHA-256/RSA/AES) أو gm (SM3/SM2/SM4)
```

تُحمّل المزوّدون من `configs/providers.yaml` عند أول تشغيل:

```yaml
providers:
  - name: deepseek
    adapter_type: openai_compatible
    base_url: https://api.deepseek.com/v1
    api_key: ${DEEPSEEK_API_KEY}
    models:
      - name: deepseek-chat
        provider_model: deepseek-chat
```

---

## النشر

عمليات النشر الأولى تمر عبر مسار التهيئة في البدء السريع (طالع أعلاه)؛ والتحديثات
اللاحقة:

```bash
docker compose --env-file .env -f deployments/docker-compose.prod.yaml up -d --build   # الإنتاج
```

على شبكات الصين، ابنِ صورة البوابة بـ `deployments/docker/Dockerfile.cn` وصدّر
`FRONTEND_DOCKERFILE=deployments/docker/Dockerfile.frontend.cn`
(مرايا Go/npm مُهيّأة مسبقاً).

كما يتضمن المستودع: إعداد Nginx جاهزاً للإنتاج (TLS، ترويسات أمان، تدفق SSE) في
`deployments/nginx/`، و Caddyfile لـ HTTPS تلقائي، ووحدة systemd، ونشر GM مخصّص
(SM2/SM3/SM4) مع GmSSL/Nginx + TLCP في `deployments/gm/`.

→ طالع [النشر](docs/deployment.md) لكل الخيارات وملاحظات التوسّع متعدد النسخ.

---

## التوثيق

- [البنية](docs/architecture.md) — تدفّق الطلبات، آلة حالة المترجم، محرك التراجع
- [التوجيه و Failover](docs/routing-and-failover.md) — الاستراتيجيات، قاطع الدائرة، تصنيف الأخطاء
- [بوابة MCP](docs/mcp-gateway.md) — النقل، تحكم وصول لكل أداة، بيانات اعتماد مُشفّرة
- [مرجع الـ API](docs/api-reference.md) — مرجع كامل لنقاط النهاية
- [النشر](docs/deployment.md) — كل متغيّرات النشر
- [سجل التغييرات](CHANGELOG.md) — تاريخ الإصدارات

---

## خارطة الطريق

CrossLink قيد التطوير النشط. التركيز الحالي:

- [x] حواجز وقائية للمزوّدين مع توجيه واعٍ بالصحة
- [x] ملاحظة توزيع التوجيه (`/admin/api/routing/stats`)
- [x] عدّادات تزامن ذاتية الاستشفاء (نبضة TTL)
- [x] ترجمة OpenAI Responses API (تدفق + غير تدفق) — المحرّك ومدخل Playground في
  Community؛ مسار `/v1/responses` العام يصدر مع الإصدارات التجارية
- [x] CAPTCHA منزلق مُستضاف ذاتياً (جاهز للعزل)
- [x] محرّكات حواجز مجتمعية (كلمات مفتاحية / طول / كشف بيانات اعتماد) مع إدارة CRUD
- [x] Playground مدمج للإدارة (محادثة، صور، صوت، فيديو، Responses)
- [x] وضع تجريبي بلا تكلفة (مزوّد وهمي + صفحة `/demo` عامة)
- [x] مواصفة OpenAPI مدمجة على `/openapi.json`
- [x] ترحيل بلا تغيير مفاتيح: استيراد مفاتيح المزوّدين الحالية كما هي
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

```bash
make build          # بناء الملف التنفيذي (bin/crosslink)
make run            # تشغيل الخادم
make test           # تشغيل كل الاختبارات
make lint           # تشغيل golangci-lint
make clean          # إزالة نتاجات البناء
```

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
