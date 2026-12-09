# Arquitectura del servicio online

> Documento técnico. Define **cómo** se construye el servicio online descrito en
> [`online-registry.md`](online-registry.md). Describe componentes, topología,
> esquema de datos, APIs, flujos, seguridad y operación.

## 1. Alcance y principios

El servicio online es un **registro de compatibilidad y una base de
conocimiento de resultados de upgrade** para proyectos Drupal. Expone esa
información por REST y por MCP remoto, y recibe telemetría opt-in desde los
clientes locales.

Principios de diseño:

1. **El servidor no muta proyectos.** Sigue siendo de solo lectura y
   agregación. Los guards de mutación (`session`, `runstate`, `backup`) se
   quedan en local. Un fallo del servicio nunca puede romper el pipeline de un
   usuario.
2. **Postgres es la única fuente de verdad.** Datos estructurados y vectores
   viven en la misma base (`pgvector`).
3. **Degradación limpia.** El cliente local funciona sin conexión; lo remoto es
   una mejora con *fallback* a `internal/drupalorg`.
4. **Evidencia, no prosa.** Las respuestas llevan `n_samples`, `confidence` y
   procedencia. Nunca se presenta una inferencia como certeza.
5. **Saneado por defecto.** No se almacena texto crudo con posibles secretos.

## 2. Vista de contenedores

```text
┌──────────────┐        ┌────────────────────────────┐
│  Agente      │        │        SERVIDOR ONLINE      │
│ (Claude/     │        │                             │
│  Codex/      │ stdio  │  ┌──────────┐  ┌─────────┐  │
│  OpenCode)   │◄──────►│  │ API REST │  │ MCP GW  │  │
└──────┬───────┘        │  └────┬─────┘  └────┬────┘  │
       │                │       │             │       │
┌──────▼───────┐        │       ▼             ▼       │
│  drup local  │ HTTPS  │  ┌────────────────────────┐ │
│  CLI + MCP   │◄──────►│  │   CAPA DE SERVICIO      │ │
│  + registry  │        │  │  compat · verdicts ·    │ │
│    (cliente) │        │  │  error-search · ingest  │ │
└──────┬───────┘        │  └───────┬────────┬────────┘ │
       │ telemetría     │          │        │          │
       │ opt-in         │  ┌───────▼──┐ ┌───▼────────┐ │
       └───────────────►│  │ CACHÉ    │ │ POSTGRES   │ │
                        │  │ (Redis)  │ │ +pgvector  │ │
                        │  └──────────┘ └─────▲──────┘ │
                        │                      │        │
                        │  ┌───────────────────┴─────┐  │
                        │  │  WORKERS DE INGESTA      │  │
                        │  │  (cron + cola de jobs)   │  │
                        │  │  drupal.org · minería    │  │
                        │  └──────────────────────────┘  │
                        └────────────────────────────┘
```

## 3. Componentes

### 3.1 API REST

- Proceso HTTP en Go, sin frameworks pesados (`net/http` + `chi`/`gorilla` o
  `stdlib` según preferencia del repo).
- Responsabilidad: autenticación por API key, validación de parámetros, acceso
  a la capa de servicio, serialización, códigos de error, rate limiting.
- No contiene lógica de dominio: delega en la capa de servicio.

### 3.2 Gateway MCP

- Implementa la MCP **Streamable HTTP transport** (POST + SSE).
- Traduce `tools/call` a llamadas de la capa de servicio, igual que
  `internal/mcp/server.go` hace hoy con stdio.
- Emite el **mismo envelope** que el MCP local (`status`, `summary`, `payload`,
  `operation_state`) para que los agentes no tengan que aprender un formato nuevo.
- Autentica con `Authorization: Bearer <api-key>`.

### 3.3 Capa de servicio

Casos de uso, independientes del transporte:

- `CompatService`: matriz módulo ↔ core, release recomendada.
- `VerdictService`: veredictos agregados de saltos concretos.
- `ErrorSearchService`: búsqueda híbrida de errores y resoluciones.
- `TelemetryService`: ingestión idempotente de informes.
- `SyncService`: sirve el "delta" de cambios desde un timestamp para invalidar
  cachés de cliente.

### 3.4 Workers de ingesta

Procesos desacoplados que mantienen la base actualizada:

- **`crawl-releases`**: recorre el catálogo de proyectos y sincroniza
  `releases` + `module_core_compat`.
- **`crawl-core`**: sincroniza `core_releases` (versiones, PHP mínimo/recomendado).
- **`crawl-advisories`**: seguridad y releases inseguras.
- **`mine-issues`** (Fase 5): bootstrap por minería con peso bajo.
- **`recompute-verdicts`**: recalcula `compat_verdicts` tras nuevas ingestas.
- **`embed-pending`**: genera embeddings pendientes de error/resolución.

### 3.5 Planificador / cola

Un planificador simple (cron o `river`/`asynq` sobre Postgres/Redis) encola
trabajos. Los jobs son **idempotentes** y llevan clave natural (p. ej.
`crawl-releases:{project}:{branch}`) para poder reintentarse sin duplicar.

### 3.6 Caché

Redis (o `ristretto` en proceso) para: resultados de compatibilidad y
veredictos con TTL corto, y contadores de rate limiting. La caché es
**prescindible**: si cae, el sistema sigue sirviendo desde Postgres.

## 4. Topología de despliegue

- **Compute**: contenedores para `api`, `mcp-gateway` (pueden ser el mismo
  binario con dos listeners) y `workers`. Un solo binario Go con subcomandos
  (`serve`, `worker`) simplifica el despliegue.
- **Base de datos**: Postgres gestionado con `pgvector`. Se recomienda
  **Tiger Cloud (Timescale)**: soporta vectores nativos, backups gestionados y
  tiene plan gratuito para el MVP. Alternativas: cualquier Postgres gestionado
  con la extensión `vector` (Neon, Supabase, RDS con pgvector).
- **Caché**: Redis gestionado o instancia pequeña.
- **Almacenamiento de objetos**: opcional, para artefactos grandes (informes,
  volcados), si se decide no guardarlos en Postgres.
- **Secretos**: variables de entorno inyectadas por la plataforma, nunca en el
  repositorio.

Despliegue de referencia:

```text
[ LB / TLS ] ── api+mcp (N réplicas) ── Postgres (pgvector)
                          │
                          └── Redis
[ cron ] ── workers (M réplicas, sin estado)
```

## 5. Flujos principales

### 5.1 Consulta de compatibilidad

```text
Cliente → GET /v1/modules/{module}/compat?core=11
  → auth(api_key) → rate limit
  → caché? hit → respond
  → CompatService: SELECT releases JOIN module_core_compat WHERE core_major=11
  → serializa {recommended, alternatives, maintenance_status, matrix}
  → escribe caché (TTL) → responde
```

### 5.2 Veredicto de un salto

```text
Cliente → GET /v1/verdicts?module=commerce&from=2.3&to=3.1&core_from=10&core_to=11
  → VerdictService: lee compat_verdicts (proyecto + arista)
  → si n_samples < k → status=insufficient_data con el conteo real
  → si no → {success_rate, confidence, known_issues[], resolutions[]}
```

### 5.3 Búsqueda de error (RAG)

```text
Cliente → POST /v1/errors/search {error_text, module?, core?}
  → saneado + fingerprint del texto
  → match exacto por fingerprint (clusters conocidos)
  → si no hay → embedding → similitud pgvector (top-N)
  → devuelve clusters + resoluciones + similitud + conteo
```

### 5.4 Ingesta de telemetría

```text
Cliente → POST /v1/reports {request_id, ...informe...}
  → auth → validar esquema → saneado
  → ¿existe request_id? → devuelve la respuesta guardada (idempotencia)
  → INSERT upgrade_reports
  → encola recompute-verdicts + embed-pending
  → 202 Accepted {report_id, status}
```

### 5.5 Sincronización incremental del cliente

```text
Cliente → GET /v1/sync?since=<RFC3339>
  → SyncService: projects/releases con synced_at > since
  → {changed_modules[], cursor}
  → el cliente invalida su caché local solo de esos módulos
```

## 6. Modelo de datos

DDL de referencia (Postgres 16 + `pgvector`). Los tipos exactos pueden
ajustarse, pero las invariantes (claves naturales, agregados,
trazabilidad) deben mantenerse.

### 6.1 Catálogo (oráculo)

```sql
CREATE EXTENSION IF NOT EXISTS vector;

CREATE TABLE projects (
  id               BIGSERIAL PRIMARY KEY,
  machine_name     TEXT NOT NULL UNIQUE,
  title            TEXT,
  project_type     TEXT,              -- module | theme | profile
  maintenance_status TEXT,
  popularity       INTEGER,
  synced_at        TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE releases (
  id                 BIGSERIAL PRIMARY KEY,
  project_id         BIGINT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  version            TEXT NOT NULL,
  version_major      INTEGER,         -- derivado, para consultas
  tag                TEXT,
  core_compatibility TEXT,            -- p.ej. "^10.3 || ^11"
  release_status     TEXT,            -- published | ...
  release_date       TIMESTAMPTZ,
  security_covered   BOOLEAN,
  insecure           BOOLEAN,
  UNIQUE (project_id, version)
);

CREATE TABLE core_releases (
  version          TEXT PRIMARY KEY,
  php_min          TEXT,
  php_recommended  TEXT,
  supported_until  TIMESTAMPTZ
);

-- Tabla derivada: una fila por (proyecto, release, major de core) compatible.
CREATE TABLE module_core_compat (
  project_id      BIGINT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  release_version TEXT NOT NULL,
  core_major      INTEGER NOT NULL,
  PRIMARY KEY (project_id, release_version, core_major)
);
```

`module_core_compat` se rellena aplicando
`constraintMatchesDrupal(core_compatibility, major)` — la función que ya existe
en `internal/drupalorg`. Así la consulta caliente es un `JOIN` trivial.

### 6.2 Base de conocimiento

```sql
CREATE TABLE upgrade_reports (
  id                BIGSERIAL PRIMARY KEY,
  request_id        UUID NOT NULL,
  client_id         UUID,
  source_kind       TEXT NOT NULL,     -- internal | attested | anonymous | mined
  project_id        BIGINT NOT NULL REFERENCES projects(id),
  from_version      TEXT,
  to_version        TEXT,
  core_from         INTEGER,
  core_to           INTEGER,
  php_version       TEXT,
  env_kind          TEXT,              -- ddev | lando | docker4drupal | direct | unknown
  drup_version      TEXT,
  status            TEXT NOT NULL,     -- success | failed | partial | rolled_back
  error_fingerprint TEXT,              -- sha256 del mensaje normalizado
  error_message     TEXT,              -- saneado, nunca crudo por defecto
  resolution_text   TEXT,
  patches           JSONB,
  duration_ms       BIGINT,
  attestation       JSONB,
  occurred_at       TIMESTAMPTZ,
  submitted_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE (request_id)
);
CREATE INDEX ON upgrade_reports (project_id, core_from, core_to);
CREATE INDEX ON upgrade_reports (error_fingerprint);

CREATE TABLE error_clusters (
  id              BIGSERIAL PRIMARY KEY,
  fingerprint     TEXT NOT NULL UNIQUE,
  normalized_text TEXT,
  first_seen      TIMESTAMPTZ,
  last_seen       TIMESTAMPTZ,
  occurrences     INTEGER NOT NULL DEFAULT 0
);

-- Agregado servido a los agentes.
CREATE TABLE compat_verdicts (
  project_id      BIGINT NOT NULL REFERENCES projects(id),
  from_version    TEXT NOT NULL,
  to_version      TEXT NOT NULL,
  core_from       INTEGER NOT NULL,
  core_to         INTEGER NOT NULL,
  n_samples       INTEGER NOT NULL,
  success_rate    REAL NOT NULL,
  confidence      REAL NOT NULL,
  known_issue_ids JSONB,
  last_updated    TIMESTAMPTZ NOT NULL,
  PRIMARY KEY (project_id, from_version, to_version, core_from, core_to)
);

CREATE TABLE embeddings (
  id          BIGSERIAL PRIMARY KEY,
  owner_type  TEXT NOT NULL,           -- error_cluster | report_resolution
  owner_id    BIGINT NOT NULL,
  model       TEXT NOT NULL,
  vector      vector(1536) NOT NULL,
  created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX ON embeddings USING hnsw (vector vector_cosine_ops);
```

### 6.3 Cuenta y medición

```sql
CREATE TABLE api_keys (
  id         BIGSERIAL PRIMARY KEY,
  key_hash   TEXT NOT NULL UNIQUE,     -- nunca se guarda la clave en claro
  label      TEXT,
  tier       TEXT NOT NULL,            -- free | pro | enterprise
  scopes     TEXT[] NOT NULL,
  client_id  UUID,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  revoked_at TIMESTAMPTZ
);

CREATE TABLE usage_ledger (
  id          BIGSERIAL PRIMARY KEY,
  api_key_id  BIGINT NOT NULL REFERENCES api_keys(id),
  endpoint    TEXT NOT NULL,
  units       INTEGER NOT NULL DEFAULT 1,
  ts          TIMESTAMPTZ NOT NULL DEFAULT now()
);
```

### 6.4 Invariantes

- Una **arista de upgrade** es única por `(proyecto, from, to, core_from, core_to)`.
- Las versiones se **canonicalizan** con `internal/semver` antes de escribir.
- `compat_verdicts` **nunca** se calcula al vuelo en la petición: se materializa.
- `upgrade_reports.error_message` está **saneado** salvo consentimiento explícito.

## 7. API REST

Base: `/v1`. Autenticación: `Authorization: Bearer <api-key>`.

| Método | Ruta | Propósito |
|---|---|---|
| `GET` | `/v1/modules/{module}/compat?core={major}` | Matriz de compatibilidad y release recomendada |
| `GET` | `/v1/modules/{module}/releases?core={major}` | Releases publicadas, filtradas por core |
| `GET` | `/v1/matrix/core` | Matriz de versiones de Drupal core y PHP |
| `GET` | `/v1/verdicts?module=&from=&to=&core_from=&core_to=` | Veredicto agregado de un salto |
| `POST` | `/v1/errors/search` | Búsqueda híbrida de error + resoluciones |
| `POST` | `/v1/reports` | Enviar un informe de resultado (telemetría) |
| `GET` | `/v1/sync?since=` | Delta de cambios para invalidar caché local |
| `GET` | `/v1/health` | Salud del servicio |
| `GET` | `/v1/meta` | Versión, ventana de datos, límites del plan |

### 7.1 Ejemplo de respuesta — compatibilidad

```json
{
  "status": "pass",
  "summary": "commerce: 3 recomendadas para Drupal 11",
  "payload": {
    "module": "commerce",
    "target_core": 11,
    "maintenance_status": "actively_maintained",
    "recommended": { "version": "3.1.0", "core_compatibility": "^10.3 || ^11", "is_stable": true },
    "alternatives": [ { "version": "3.0.2", "core_compatibility": "^10.3 || ^11" } ],
    "known_issues": [],
    "data_freshness": "2026-10-07T03:00:00Z"
  }
}
```

### 7.2 Ejemplo de respuesta — veredicto

```json
{
  "status": "pass",
  "summary": "Salto commerce 2.3→3.1 en D10→D11: 92% éxito (n=41)",
  "payload": {
    "module": "commerce",
    "edge": { "from": "2.3", "to": "3.1", "core_from": 10, "core_to": 11 },
    "n_samples": 41,
    "success_rate": 0.92,
    "confidence": 0.78,
    "known_issues": [
      { "issue_id": 8123, "summary": "Requiere patch de commerce_shipping", "occurrences": 3 }
    ],
    "resolutions": [
      { "text": "Aplicar patch #3412345 antes de composer update", "occurrences": 3 }
    ]
  }
}
```

### 7.3 Códigos de error

| HTTP | Significado |
|---|---|
| `400` | Parámetros inválidos (p. ej. `core` no numérico) |
| `401` | API key ausente o inválida |
| `403` | Plan sin acceso a ese endpoint |
| `404` | Módulo desconocido (`status: not_found`, no error de protocolo) |
| `409` | `request_id` reutilizado con contenido distinto |
| `422` | Informe de telemetría con esquema inválido |
| `429` | Rate limit o cuota agotada |
| `503` | Backend no disponible (incluye cabecera `Retry-After`) |

## 8. MCP remoto

- **Transporte**: MCP Streamable HTTP (POST con respuesta JSON o SSE).
- **Autenticación**: `Authorization: Bearer <api-key>`; se resuelve a `tier` y
  `scopes` antes del despacho.
- **Herramientas**: `remote_module_compat`, `remote_upgrade_verdict`,
  `remote_error_lookup`, `remote_sync_gap`, `remote_report_outcome`.
- **Envelope**: idéntico al del MCP local (ver `docs/mcp-tools.md`, §1.1):
  `status`, `summary`, `payload` y `operation_state` cuando aplique. Los
  errores de herramienta van en el canal `result` con `status: "fail"`, no como
  error JSON-RPC.
- **Idempotencia**: `remote_report_outcome` usa `request_id`; repetir un id
  completado devuelve la respuesta almacenada; reutilizarlo con otro contenido
  se rechaza.

### 8.1 Mapa entre MCP local y remoto

| MCP local (hoy) | MCP remoto (nuevo) |
|---|---|
| `contrib_check` | `remote_module_compat` |
| `contrib_upgrade_path` | `remote_module_compat` (recomendación) |
| `module_release_info` | `remote_module_compat` (releases) |
| `drupal_version_matrix` | `remote_module_compat` (matriz) |
| — | `remote_upgrade_verdict` |
| — | `remote_error_lookup` |
| — | `remote_sync_gap` |
| — | `remote_report_outcome` |

## 9. Caché e invalidación

- **Compatibilidad y veredictos**: caché en Redis con TTL (p. ej. 15 min
  compatibilidad, 5 min veredictos) más invalidación activa cuando
  `recompute-verdicts` o `crawl-releases` terminan.
- **Cliente local**: caché en disco (`.drup/registry-cache`) con `ETag`/`since`.
  `remote_sync_gap` permite invalidar solo lo cambiado.
- **Clave de caché**: deriva de `(endpoint, módulo, core, arista)`
  canonicalizado.
- **Degradación**: si Redis cae, se consulta Postgres directamente. La caché
  nunca es fuente de verdad.

## 10. Pipeline de ingesta

1. **Descubrimiento**: lista de proyectos activos (popularidad, uso, o listado
   completo de drupal.org). Se prioriza por popularidad.
2. **Sincronización por proyecto**: `FetchReleaseHistory` → upsert en
   `releases`; recalcular `module_core_compat`; actualizar `projects.synced_at`.
3. **Core**: `crawl-core` mantiene `core_releases`.
4. **Seguridad**: `crawl-advisories` marca `insecure`/`security_covered`.
5. **Recompute**: `recompute-verdicts` recalcula `compat_verdicts` desde
   `upgrade_reports` de forma incremental (solo aristas afectadas).
6. **Embeddings**: `embed-pending` procesa los textos nuevos.

Consideraciones:

- **Rate limiting hacia drupal.org**: cola con concurrencia limitada y backoff
  exponencial (el cliente de `internal/drupalorg` ya reintenta 412/429/5xx).
- **Idempotencia**: cada job usa clave natural; reintentar no duplica.
- **Ventanas**: la ingesta corre en horario de baja carga; la frescura se
  declara en `/v1/meta` y en cada respuesta (`data_freshness`).

## 11. Fingerprinting, saneado y embeddings

### 11.1 Saneado

Antes de persistir cualquier `error_message`:

- elimina rutas absolutas y nombres de usuario;
- elimina hostnames, IPs y cadenas de conexión;
- enmascara tokens, hashes de commit y números de línea;
- trunca a un máximo razonable.

### 11.2 Fingerprint

```text
normalize(msg):
  lower → reemplaza números por "N" → colapsa espacios/whitespace →
  elimina timestamps → elimina rutas entre comillas
fingerprint = sha256(normalize(msg))
```

### 11.3 Embeddings

- Modelo de embeddings configurable; dimensión fijada por el esquema
  (`vector(1536)` como referencia).
- Se embeben: texto normalizado del cluster de error y `resolution_text`.
- Búsqueda: primero *fingerprint* exacto; si no hay, similitud coseno (`hnsw`).
- El resultado siempre incluye `similarity` y `occurrences` para que el agente
  juzgue; la búsqueda **no** decide compatibilidad.

### 11.4 Confianza

```text
success_rate = (s + α) / (n + α + β)         # suavizado de Laplace
peso = w_source * decay(recencia)
confidence = f(n, dispersión de pesos, diversidad de clientes)
```

`w_source`: interno > verificado > anónimo > minado. Con `n < k` el veredicto
se sirve como `insufficient_data`, con el conteo real.

## 12. Seguridad

### 12.1 Modelo de amenazas

| Amenaza | Mitigación |
|---|---|
| Envenenamiento de veredictos | Ponderación por reputación, firmas, detección de outliers, moderación de clusters |
| Fuga de secretos por telemetría | Saneado por defecto; crudo solo con consentimiento y cifrado |
| Abuso de API | API keys, rate limiting por clave y plan, cuotas |
| Enumeración de datos | Respuestas sin exponer PII de terceros; agregados, no informes individuales |
| SSRF / inyección | Solo se consumen endpoints fijos de drupal.org; parámetros validados |
| Robo de claves | Solo se guarda `key_hash`; rotación y revocación |

### 12.2 Autorización

- `scopes`: `compat:read`, `verdict:read`, `error:read`, `report:write`,
  `sync:read`, `admin`.
- El `tier` limita rate y endpoints (free sin acceso completo a la KB).

### 12.3 Cumplimiento

- Respeto de la licencia de drupal.org en datos minados, con atribución.
- Política de retención de telemetría y derecho de supresión por `client_id`.

## 13. Observabilidad

- **Métricas**: peticiones, latencia por endpoint (p50/p95/p99), tasa de error,
  *cache hit ratio*, profundidad de colas, edad de la última ingesta,
  `n_samples` medios por veredicto.
- **Logs**: estructurados, sin secretos; cada petición lleva un `request_id`.
- **Trazas**: propagación de `trace_id` de extremo a extremo.
- **Alertas**: caída de ingesta, latencia alta, tasa de `5xx`, abuso de cuota.

## 14. Escalado y SLOs

- **Lectura intensiva**: la API escala horizontalmente (sin estado) detrás de
  un balanceador; Postgres con réplicas de lectura para consultas pesadas.
- **Escritura de telemetría**: se acepta de forma asíncrona (202) y se procesa
  en workers.
- **SLOs objetivo del MVP**:
  - disponibilidad mensual ≥ 99.5%;
  - p95 de `/v1/modules/{m}/compat` < 150 ms (con caché);
  - p95 de `/v1/errors/search` < 400 ms;
  - frescura de catálogo ≤ 24 h.

## 15. Configuración y variables de entorno

```dotenv
DATABASE_URL=postgres://user:pass@host:5432/db?sslmode=require
REDIS_URL=redis://host:6379
API_BASE_URL=https://registry.example.com
EMBEDDING_MODEL=text-embedding-<modelo>
EMBEDDING_DIM=1536
INGEST_CONCURRENCY=4
VERDICT_MIN_SAMPLES=3
CACHE_TTL_COMPAT=900
CACHE_TTL_VERDICT=300
LOG_LEVEL=info
```

Lado cliente (`drup`):

```dotenv
DRUP_REGISTRY_URL=https://registry.example.com
DRUP_REGISTRY_API_KEY=<clave>
DRUP_REGISTRY_TELEMETRY=off|anonymous|full
```

## 16. Modos de fallo y degradación

| Fallo | Comportamiento |
|---|---|
| Servicio caído | El cliente usa `internal/drupalorg` (modo offline) |
| Postgres lento | Caché sirve compatibilidad; veredictos pueden devolver `stale` |
| Redis caído | Se consulta Postgres; sin caché, mayor latencia |
| Ingesta retrasada | Las respuestas declaran `data_freshness` antigua |
| drupal.org caído | La ingesta reintenta; los datos ya sincronizados siguen sirviéndose |
| Embeddings no disponibles | La búsqueda cae a fingerprint exacto |

## 17. Layout de módulos Go

Restricción clave: los paquetes `internal/` **no son importables entre
repositorios**. Para reutilizar `drupalorg` y `semver` hay que elegir:

**Opción A — módulo compartido (recomendada a largo plazo).**

```text
github.com/nireneko/drup-kit/        # módulo Go nuevo
  drupalorg/                          # movido desde internal/drupalorg
  semver/                             # movido desde internal/semver

github.com/nireneko/drup/            # CLI + MCP local (usa drup-kit)
  internal/registry/                  # cliente HTTP nuevo
  internal/mcp/                       # tools remotas (proxy)

github.com/nireneko/drup-registry/   # servicio online
  cmd/registry/                       # serve + worker
  internal/service/                   # CompatService, VerdictService, ...
  internal/store/                     # Postgres
  internal/ingest/                    # workers
  internal/api/                       # REST + MCP gateway
```

**Opción B — servicio en el mismo módulo (más simple al principio).**

```text
cmd/mcp-remote/                       # entrada del servicio online
internal/registryserver/              # service + store + ingest + api
internal/registry/                    # cliente HTTP para el CLI local
```

Opción B acelera el MVP; Opción A es la correcta cuando el servicio se
convierte en producto independiente. La decisión es de Fase 0.

## 18. Estrategia de testing

- **Unitarios**: `CompatService`, `VerdictService`, fingerprinting, saneado.
  La lógica de compatibilidad ya está cubierta por los tests de
  `internal/drupalorg`.
- **Integración**: Postgres real (contenedor) para el esquema, los agregados y
  las consultas `pgvector`.
- **Contrato**: comparar el envelope REST/MCP con el contrato del MCP local;
  verificar que las herramientas remotas y locales son consistentes.
- **Ingesta**: fixtures del feed XML y de `api-d7` (ya existen en
  `internal/drupalorg/testdata`) para probar la sincronización sin red.
- **E2E**: `drup` en modo remoto contra un servicio de prueba, con *fallback*
  verificado cuando el servicio responde 503.

## 19. Fases de implementación

1. **Fase 0 — Fundaciones**: decidir empaquetado (A/B), definir el esquema,
   esqueleto de `serve`/`worker`, CI.
2. **Fase 1 — Oráculo**: ingesta de releases y core; endpoints
   `/compat`, `/releases`, `/matrix`; MCP `remote_module_compat`; caché y
   fallback del cliente.
3. **Fase 2 — KB**: tabla `upgrade_reports`, saneado y fingerprint,
   `compat_verdicts`, `/verdicts`, `remote_upgrade_verdict`,
   `remote_report_outcome`.
4. **Fase 3 — RAG**: embeddings, `hnsw`, `/errors/search`,
   `remote_error_lookup`.
5. **Fase 4 — Producto**: API keys, planes, cuotas, medición de uso, panel.
6. **Fase 5 — Bootstrap y comunidad**: minería de drupal.org, moderación,
   ponderación por reputación.
