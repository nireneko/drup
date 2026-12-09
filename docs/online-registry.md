# Registro online y base de conocimiento de upgrades

> Documento de producto y diseño. Describe **qué** se construye y **por qué**.
> Para la arquitectura técnica del servicio, ver
> [`online-service-architecture.md`](online-service-architecture.md).

## 1. Contexto

`drup` es hoy una herramienta local: un CLI en Go, un servidor MCP que habla
stdio (sin puerto de red) y un conjunto de roles de agente. Toda la inteligencia
sobre Drupal se obtiene **en el momento** desde `drupal.org`:

- `internal/drupalorg` consulta el feed XML de `updates.drupal.org/release-history`
  y el endpoint `api-d7` de `drupal.org`.
- `contrib_check`, `contrib_upgrade_path` y `module_release_info` derivan
  compatibilidad a partir de esos datos.
- `drupal_version_matrix` mantiene una tabla estática de compatibilidad de core.

Ese enfoque funciona, pero tiene tres límites:

1. **Latencia y fragilidad**: cada consulta depende de la red y de la
   disponibilidad de drupal.org. Hay reintentos, timeouts y parseo de feeds.
2. **No hay memoria**: si ayer alguien actualizó `commerce` de `2.3` a `3.1`
   en un salto de Drupal 10 a 11 y encontró un problema, nadie lo sabe. El
   conocimiento se pierde al cerrar la sesión del agente.
3. **Respuestas pobres**: el feed dice "esta release declara `^10.3 || ^11`",
   pero no dice "el salto concreto funcionó en 40 sitios" ni "falla si tienes
   el patch X aplicado".

Este documento propone un servicio online que resuelve los tres: un **registro
central de compatibilidad** y una **base de conocimiento de resultados de
upgrade**.

## 2. Las dos capacidades

Es fundamental no mezclarlas: se alimentan distinto y responden preguntas
distintas.

### 2.1 Oráculo de compatibilidad (datos deterministas)

Pregunta: *"Para el módulo `commerce` y core 11, ¿qué versiones son
compatibles y cuál debería instalar?"*

Es la misma pregunta que ya responden `contrib_check`, `contrib_upgrade_path` y
`module_release_info`, pero **precalculada, cacheada y consultable al
instante**. El servidor sincroniza drupal.org en segundo plano y sirve una
matriz de compatibilidad ya resuelta, sin que el cliente toque la red de
drupal.org.

### 2.2 Base de conocimiento de resultados (datos observados)

Pregunta: *"¿Actualizar Commerce de 2.3 a 3.1 en un salto D10→D11 funcionó o
rompió? ¿Qué error salió y cómo se resolvió?"*

Esta es la capacidad que **no existe en ningún sitio** y que constituye el foso
competitivo del producto. Se construye a partir de:

- Telemetría opt-in de las ejecuciones locales de `drup`.
- Minería de issue queues y commits de drupal.org (bootstrap inicial).
- Ejecuciones internas del propio equipo.

## 3. Decisión de diseño: RAG híbrido, no RAG puro

La tentación es "meter todo en un vector store". Es la herramienta equivocada
para la pregunta principal:

- *"¿Es compatible X con Y?"* es una consulta **estructurada y exacta**. Un
  embedding no te da una respuesta booleana fiable, y una alucinación de
  compatibilidad puede romper el sitio de un cliente.
- *"Tengo este stack trace, ¿ya lo vimos y cómo se arregló?"* sí es una
  pregunta **difusa y semántica**, porque los mensajes de error varían en
  rutas, hashes y números de línea.

Por tanto:

| Pregunta | Mecanismo | Fuente de verdad |
|---|---|---|
| Compatibilidad módulo ↔ core | SQL estructurado + agregados | Postgres |
| Veredicto de un salto concreto | SQL sobre `compat_verdicts` | Postgres |
| "¿Qué versión instalo?" | SQL sobre releases + semver | Postgres |
| "Error parecido y su solución" | Búsqueda vectorial (pgvector) | Postgres + embeddings |

Todo vive en **un solo Postgres con `pgvector`**. No hay vector store aparte:
menos operaciones, una sola copia de seguridad, transacciones consistentes
entre datos estructurados y embeddings.

## 4. Fuentes de datos

### 4.1 Ingesta desde drupal.org (autoritativa, programada)

| Fuente | Endpoint | Qué aporta |
|---|---|---|
| Release history | `updates.drupal.org/release-history/{project}/{branch}` | Versiones, `core_compatibility`, estado, fecha, seguridad |
| api-d7 node | `drupal.org/api-d7/node.json?field_project_machine_name={project}` | Metadatos de proyecto, maintainers, uso |
| api-d7 issues | `drupal.org/api-d7/node.json?...` | Issue queue, patches, estado RTBC |
| Core releases | `updates.drupal.org/release-history/drupal/current` | Versiones de core, PHP mínimo/recomendado |
| Advisory | feed de seguridad de drupal.org | Releases inseguras / cobertura de seguridad |
| git.drupalcode.org | `{project}.info.yml`, `composer.json` | `core_version_requirement` real por rama |

Esta ingesta reutiliza exactamente la lógica ya escrita en
`internal/drupalorg` (`FetchReleaseHistory`, `ModuleReleaseInfo`,
`UpgradePath`, `CheckRelease`), por lo que no hay que reinventar el parseo.

### 4.2 Telemetría de resultados (el foso)

Cada ejecución local puede enviar, si el usuario lo autoriza, un **informe de
resultado**. Campos mínimos:

- Identidad del salto: módulo, `from_version`, `to_version`, `core_from`, `core_to`.
- Entorno: versión de PHP, tipo de entorno (ddev/lando/docker/direct), versión de drup.
- Resultado: `success | failed | partial | rolled_back`.
- Evidencia: mensaje de error (saneado), fingerprint, resolución aplicada, patches.
- Procedencia: `client_id`, firma opcional, `source_kind`.

La telemetría es **opt-in y explícita**. Nunca se activa por defecto, y se
expone como una opción en el paso de `generate_report`.

### 4.3 Bootstrap por minería (día 1)

Al no haber usuarios al principio, la KB necesita datos iniciales. Se pueden
minar issue queues y commits de drupal.org buscando patrones como "upgraded X
to Y", "fails on Drupal 11", etc. Es trabajo imperfecto y de baja confianza,
marcado como `source_kind: mined` con peso bajo. Respeta la licencia de
drupal.org y cita siempre la fuente.

## 5. Modelo de datos (resumen)

El detalle completo, con DDL e índices, está en
[`online-service-architecture.md`](online-service-architecture.md#6-modelo-de-datos).
Resumen conceptual:

- **`projects`**: un registro por módulo/tema/perfil, con `machine_name` único.
- **`releases`**: una fila por release publicado, con su `core_compatibility`.
- **`core_releases`**: versiones de Drupal core y requisitos de PHP.
- **`module_core_compat`**: tabla derivada `(proyecto, versión, core_major)`
  para consultas instantáneas.
- **`upgrade_reports`**: los informes de resultados observados (la telemetría).
- **`error_clusters`**: agrupación de errores por fingerprint.
- **`compat_verdicts`**: el agregado consultable por los agentes, con
  `n_samples`, `success_rate`, `confidence` e `known_issue_ids`.
- **`embeddings`**: vectores de error y resolución para búsqueda semántica.
- **`api_keys`** y **`usage_ledger`**: cuentas, planes y medición de uso.

La **arista de upgrade** se define como
`(proyecto, from_version, to_version, core_from, core_to)`. La canonicalización
de versiones reutiliza `internal/semver`, de modo que `2.3.x` y `2.3.0`
colapsan a la misma arista.

## 6. Fingerprinting, confianza y veredictos

Convertir N informes dispersos en un veredicto fiable es el núcleo del valor:

1. **Sanitización**: al mensaje de error se le quitan rutas absolutas, nombres
   de base de datos, hostnames, tokens, números de línea y hashes de commit.
   El proyecto ya sigue esta filosofía ("sanitized summaries and hashes rather
   than raw secret-bearing output"); se reutiliza, y **por defecto no se
   almacena texto crudo**.
2. **Fingerprint**: normalización (minúsculas, colapso de números y espacios,
   eliminación de timestamps) más `sha256`. Agrupa en `error_clusters`.
3. **Confianza**: tasa de éxito con *suavizado de Laplace*, ponderada por
   recencia y por `source_kind` (ejecuciones internas > telemetría verificada >
   minada). No se publica un veredicto con `n_samples < k` (por ejemplo, 3):
   se devuelve `insufficient_data`.
4. **Embeddings**: solo sobre `error_message` y `resolution_text`. La búsqueda
   semántica devuelve "errores parecidos y cómo se resolvieron"; **nunca**
   decide compatibilidad.

## 7. Superficie de API y MCP

El mismo conjunto de operaciones se expone por dos transportes:

- **REST/JSON** (`/v1/...`) para el cliente Go local, CI y consumidores no-MCP.
- **MCP remoto** sobre *Streamable HTTP* para agentes, con
  `Authorization: Bearer <api-key>`. El MCP stdio actual se conserva; `drup`
  gana un **modo remoto** que proxifica estas herramientas.

Herramientas nuevas (siguiendo el patrón `ToolSpec` de `internal/mcp`):

| Tool | Entrada | Devuelve |
|---|---|---|
| `remote_module_compat` | `module, target_core` | Superset de `contrib_check` + `module_release_info` + matriz |
| `remote_upgrade_verdict` | `module, from_version, to_version, core_from, core_to` | Veredicto agregado + issues conocidos + resoluciones |
| `remote_error_lookup` | `error_text, module?, core?` | Clusters similares + fixes (RAG) |
| `remote_sync_gap` | `since` | Módulos/releases cambiados → invalidar caché local |
| `remote_report_outcome` | Payload de informe | Ingestión idempotente por `request_id` |

El contrato de respuesta mantiene el **envelope uniforme** del proyecto
(`status`, `summary`, `payload`, `operation_state`) para que los agentes lean
igual que hoy.

## 8. Integración con el cliente local

Principio rector: **`drup` debe seguir funcionando sin conexión**. Lo remoto es
una mejora, nunca una dependencia.

- Nuevo paquete `internal/registry`: cliente HTTP con caché local, timeout
  corto y *fallback* automático a `internal/drupalorg` si el servidor no
  responde.
- Configuración nueva en `docs/configuration.md`:
  `registry.url`, `registry.api_key`, `registry.telemetry` (`off | anonymous | full`).
- El servidor reutiliza `internal/drupalorg` y `internal/semver`. Como los
  paquetes `internal/` **no son importables desde otro repositorio**, hay dos
  opciones y hay que elegir una:
  1. Extraer los paquetes compartidos a un módulo Go común
     (`github.com/nireneko/drup-kit`).
  2. Mantener el servidor dentro del mismo módulo, bajo `cmd/mcp-remote` +
     `internal/registryserver`.
- La telemetría se ofrece al final del pipeline, en `generate_report`, con
  consentimiento explícito y previsualización de lo que se enviará.

## 9. Privacidad, confianza y anti-abuso

Para un producto de pago cuyos datos vienen de la comunidad, esto es crítico:

- **Envenenamiento de datos (poisoning)**: ponderar por reputación de
  `client_id`, descartar outliers, exigir firma/atestación para pesos altos,
  moderar clusters nuevos.
- **PII y secretos**: saneado obligatorio; almacenar crudo solo con
  consentimiento explícito y cifrado.
- **Sesgo por muestra pequeña**: un módulo usado solo por ti tiene `n=1`; el
  veredicto debe decirlo, no fingir consenso.
- **Licencia de drupal.org**: los datos minados deben citar la fuente y
  respetar sus términos.
- **Rate limiting y cuotas**: por `api_key` y por plan, para evitar abuso y
  proteger el backend.

## 10. Modelo de negocio

- **Free tier**: consultas de compatibilidad con atribución, límite de
  peticiones, sin acceso a la KB completa.
- **Plan de pago**: mayor rate limit, acceso completo a veredictos y a la
  búsqueda de errores, integración con CI, frescura garantizada, exports.
- **Modelo "contribuye y accede"**: quien envía telemetría opt-in obtiene
  acceso ampliado a la KB. Refuerza el efecto red.
- **Datos privados de empresa**: opción de KB privada (solo tus runs) para
  clientes que no quieren compartir. Es un *upsell* natural.

## 11. Roadmap por fases

- **Fase 0 — Preparación**: extraer `drupalorg`/`semver` a módulo compartido;
  definir el esquema Postgres; levantar esqueleto de servicio y MCP remoto.
- **Fase 1 — MVP del oráculo**: ingesta programada de drupal.org;
  `remote_module_compat` y `remote_sync_gap`; caché y fallback en el cliente.
- **Fase 2 — KB y telemetría**: `remote_report_outcome`, fingerprinting,
  `compat_verdicts`, `remote_upgrade_verdict`.
- **Fase 3 — RAG de errores**: embeddings de error y resolución;
  `remote_error_lookup`.
- **Fase 4 — Producto**: API keys, planes, medición de uso, panel y facturación.
- **Fase 5 — Bootstrap por minería** y moderación de la comunidad.

## 12. Riesgos y preguntas abiertas

- **Masa crítica**: el foso (la KB) solo vale con volumen. Hay que planear el
  bootstrap por minería y el incentivo "contribuye y accede".
- **Calidad vs cantidad**: más datos no es mejor si no se pondera por confianza.
- **Expectativas de compatibilidad**: un veredicto es evidencia observada, no
  una garantía. El lenguaje de las respuestas debe reflejarlo.
- **Coste operativo**: un Postgres con vectores y workers de ingesta tiene
  coste; el free tier debe elegirse con margen.
- **MCP remoto vs REST**: mantener dos transportes es coste de mantenimiento;
  se justifica porque el público son agentes (MCP) y CI/scripts (REST).
- **Decisión de empaquetado Go**: módulo compartido vs servicio en el mismo
  módulo. Pendiente de decidir en la Fase 0.
