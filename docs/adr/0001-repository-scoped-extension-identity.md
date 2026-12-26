# ADR-0001 — Identidade de extensões isolada por repositório

**Status:** direção arquitetural aprovada para implementação; nenhuma migration ou mudança funcional iniciada neste ADR.  
**Data:** 22/12/2026  
**Escopo:** Tsunagu (SQLite, API, sync e sandbox) + Moku Desktop (catálogo e uso das extensões).  
**Branches:** somente \`work/windows-desktop\` nos forks \`mYagoSec/Tsunagu\` e \`mYagoSec/Moku\`.

## 1. Contexto confirmado no código

A implementação atual trata \`packageName\` como identidade global em várias camadas:

- \`extensions.package_name\` tem UNIQUE global, embora a tabela já possua \`repository_id\`.
- \`extension_source_variants\` usa a chave primária \`(package_name, source_id)\`.
- A identidade de \`media_sources\` não inclui a origem do repositório; \`GetMediaSourceByIdentity\`, relink e variantes procuram por package/source sem escopo de repositório.
- \`UpsertExtension\` impede outro repositório de assumir um packageName já existente; \`applyRepoIndex\` trata \`sql.ErrNoRows\` como pacote pertencente a outro repositório e o ignora.
- Install, update e uninstall recebem packageName. Os locks, os caminhos de cache e os arquivos de artefato também são nomeados por packageName.
- O registry JVM indexa arquivos pendentes e extensões carregadas por packageName; o ID de variante atual é \`packageName@sourceId\`.
- O catálogo Moku deduplica por packageName+idioma, agrupa nomes sem repositoryId e mantém vários mapas/ações por packageName.
- As chaves atuais do Moku Sync identificam fontes e capítulos por packageName/externalId, sem repositório.

Logo, um filtro na interface ou uma nova coluna isolada não resolve. Dois APKs que declaram o mesmo packageName podem sobrescrever/ocultar o registro ou ser confundidos no runtime, cache, preferências e sync.

## 2. Objetivos e invariantes

1. Duas entradas de mesmo packageName em repositórios diferentes são extensões distintas e selecionáveis.
2. Instalar, atualizar, desinstalar, carregar, descarregar, procurar, navegar e guardar preferências sempre apontam para a entrada escolhida.
3. Duas extensões com o mesmo packageName podem executar no mesmo processo JVM, cada uma com seu classloader, sem compartilhar estado por engano.
4. A origem de cada fonte de uma obra permanece identificável mesmo depois de a extensão ser desinstalada ou o repositório ser arquivado.
5. Repositórios podem ter IDs numéricos locais diferentes entre dispositivos; Moku Sync precisa de uma identidade estável e reproduzível.
6. A identidade antiga de títulos, progresso, capítulos, bookmarks, sessões e aliases já sincronizados não pode ser reescrita em massa.
7. Bancos existentes devem migrar sem perder obras, capítulos, downloads, progresso, pastas, histórico, trackers, preferências ou referências.
8. Colisões e ambiguidades devem gerar erro explícito, nunca seleção automática de um proprietário.
9. A mesma extensão publicada em dois repositórios continua sendo duas entradas independentes, mesmo se os APKs tiverem bytes idênticos. Compartilhamento físico de bytes é uma otimização futura, não parte da primeira implementação.

## 3. Modelo de identidade decidido

### 3.1 Repositório: chave estável entre dispositivos

Adicionar uma chave estável, versionada, calculada a partir da URL do índice que o usuário adicionou:

\`repository_key = "repo:v1:" + hex(SHA-256(canonical_index_url))\`

A canonicalização será deliberadamente conservadora:

- aparar espaços externos;
- normalizar scheme e hostname para minúsculas;
- remover a porta padrão de HTTP/HTTPS;
- remover fragmento e userinfo (credenciais em username/password);
- preservar path e query exatamente, sem reescrever rotas ou parâmetros que possam ter significado para o servidor.

O hash evita colocar URL ou credenciais em chaves de sync/log. A chave não depende do ID SQLite local nem do nome editável do repositório. Repositórios diferentes ou URLs-espelho diferentes permanecem separados, mesmo que publiquem o mesmo conteúdo.

Trade-off explícito: URLs com query tokens diferentes (ou aliases/path diferentes) terão chaves diferentes. A primeira versão exige a mesma URL lógica nos dispositivos pareados; um ID estável fornecido pelo próprio repositório ou uma associação manual pode ser considerado depois. Não inferir que dois índices são iguais pelo nome, host ou packageName.

A instalação local de APK continuará usando uma namespace reservada, por exemplo \`local:sideload:v1\`, separada de qualquer repositório remoto.

### 3.2 Extensão: identidade composta no catálogo e identidade local no runtime

- No banco, a regra passa a ser UNIQUE em \`(repository_id, package_name)\`, nunca em packageName isolado.
- O ID GraphQL/SQLite da linha Extension continua sendo um ID local opaco. Ele será usado para endereçar as operações do cliente, não como identidade compartilhada por Moku Sync.
- Cada registro recebe também um \`runtime_id\` aleatório, persistente e local (UUID). Ele identifica os arquivos e a instância carregada no sandbox. Não é derivado do packageName e não é compartilhado entre dispositivos.
- O packageName declarado dentro do APK/JAR permanece intacto como metadado de compatibilidade da extensão. Ele deixa de ser a chave primária do registry.
- Configuração e preferências que hoje dependem de packageName devem ser auditadas e migradas para a identidade composta estável (repository_key + packageName), ou para o ID local quando forem estritamente de runtime.

O ID numérico local e o runtime_id não substituem a identidade estável de repositório usada em fontes/sync.

### 3.3 Variantes de idioma/source

A identidade de uma variante passa a ser:

\`(repository_key, package_name, source_id)\`

Isso preserva variantes com Source IDs iguais em APKs de repositórios diferentes. O vínculo com a Extension local pode continuar por FK local, mas a chave de proveniência sobrevive quando essa FK fica NULL.

### 3.4 Fonte de uma obra

Adicionar a cada \`media_sources\`:

- \`repository_key\` (nullable para origem histórica desconhecida);
- \`repository_name\` snapshot para exibição após arquivamento/remoção;
- manter packageName, externalId e legacy_source_id/sourceId já existentes.

A identidade nova de fonte é:

\`(repository_key, package_name, legacy_source_id, external_id)\`

A restrição/índice único deve incluir essa tupla quando repository_key for conhecido. Registros antigos sem origem recuperável permanecem com repository_key NULL e não podem ser associados automaticamente por packageName.

A consulta da fonte retorna o nome atual do repositório quando a linha ainda existe e, como fallback, o nome snapshot. No Moku, a fonte mostrará extensão + repositório; quando a origem não existir nos dados antigos, exibirá “origem não registrada”. O nome da extensão continuará aparecendo mesmo se não instalada.

## 4. Ciclo de vida do repositório: arquivar em vez de apagar

A exclusão atual move extensões instaladas para Sideloaded e remove outras por cascade. Isso destrói a proveniência que precisamos preservar e mistura origens diferentes.

A operação de remover um repositório deve passar a arquivá-lo:

- marcar \`archived_at\` (ou estado equivalente);
- ocultá-lo da lista normal de repositórios e parar sincronização/descoberta do índice;
- manter a linha do repositório, suas extensões instaladas e a chave original;
- manter as fontes e variantes vinculadas àquele repository_key;
- extensões já instaladas continuam funcionando; não são movidas para Sideloaded;
- adicionar novamente a mesma URL/key reativa o registro arquivado, atualiza os metadados do índice e reconecta somente as fontes da mesma identidade;
- uma remoção física/purga de metadados, caso venha a existir, será uma ação separada e explícita.

A namespace Sideloaded continua exclusiva para APK/JAR instalado manualmente. Essa mudança impede que dois repositórios com o mesmo packageName sejam colapsados quando um deles for arquivado.

## 5. Backend, GraphQL e sandbox

### API

- Manter \`Extension.id\` como identificador local opaco e expor \`repositoryId\`/metadados do repositório.
- Adicionar mutações endereçadas por Extension ID para instalar, atualizar e desinstalar.
- Atualizar o Moku para usar essas mutações e IDs, nunca packageName sozinho.
- Manter temporariamente os wrappers antigos por packageName para compatibilidade: só podem executar quando houver exatamente uma correspondência; se houver duas ou mais, devem retornar erro explícito de ambiguidade.
- Consultas de catálogo, disponibilidade, atualização e preferências devem ser filtradas/endereçadas pela identidade composta. Não usar packageName para escolher a extensão silenciosamente.

### Cache e arquivos

- Cache de APK/JAR, nome de arquivo no diretório do sandbox, locks, fila de instalação e estado de update devem ser namespaced por runtime_id.
- Na primeira migração, mapear os artefatos legados \`packageName-version.ext\` para a linha única que existia no schema antigo. Renomear de forma atômica; se a correspondência ou destino não for inequívoco, preservar o arquivo antigo e reportar diagnóstico, sem sobrescrever outro artefato.
- Artefatos novos de duas extensões com packageName igual nunca compartilham caminho mutável.

### Sandbox JVM

- O ExtensionRegistry deve indexar pendingFiles, extensões carregadas, locks e gates por runtime_id.
- O RPC continua aceitando um ID interno, mas passa a enviar runtime_id; a variante pode continuar sendo endereçada como runtime_id + sourceId.
- LoadedExtension mantém separadamente runtime_id e packageName declarado no APK.
- O caminho do arquivo usa runtime_id. O loader deve validar que o packageName declarado coincide com os metadados esperados da linha do banco.
- Testar classloaders independentes com dois APKs que declaram o mesmo packageName, inclusive quando contêm versões diferentes das mesmas classes.

## 6. Moku Sync: codec v2 e negociação obrigatória

IDs SQLite e runtime_id são locais e nunca devem entrar no CRDT.

Para identidades novas, introduzir um codec de chave v2 versionado e não ambíguo (tuplas serializadas canonicamente, com encoding seguro, não concatenação simples de campos livres):

- source key: repository_key + packageName + sourceId + externalId;
- chapter key: source key + chapter externalId;
- títulos novos usam uma sync_key derivada da primeira fonte v2;
- títulos existentes conservam exatamente sua sync_key v1, seus aliases e registros CRDT atuais. Não reescrever chaves antigas durante a migration;
- ao mudar a fonte ativa, a sync_key congelada do título continua estável, como no contrato atual.

**Bloqueio de compatibilidade:** peers antigos interpretam chaves por packageName e podem descartar uma chave v2 que não entendam. Antes de transmitir operações v2, o protocolo Moku Sync precisa anunciar/negociar capacidade de source identity v2. Se o outro dispositivo não suportar, não enviar operações v2 nem fingir sucesso; retornar estado/erro explícito pedindo atualização do peer. O sync legado continua operando enquanto não houver dados que exijam a capacidade nova.

A implementação dessa negociação depende de uma auditoria específica do handshake/versão do serviço de sync antes de alterar o formato das operações. Essa prova técnica é obrigatória; não implementar v2 apenas mudando os delimitadores das chaves.

## 7. Backup e dados antigos

- Backup SQLite completo preserva repository_key, runtime_id, fontes e snapshots.
- Mihon/Tachiyomi \`.tachibk\` não contém identidade de repositório. Ao importar, preencher a origem apenas quando houver uma correspondência única e verificável; se dois repositórios puderem corresponder, manter origem desconhecida e permitir associação explícita depois.
- Backfill da migration só pode usar relações ainda verificáveis: Extension atual → Repository atual → repository_key. Para registros cujo extension_id já foi perdido ou movido para Sideloaded antes do snapshot, repository_key permanece NULL/unknown.
- Nunca inferir origem por nome de extensão, packageName, idioma, URL externa ou repositório que por acaso estiver instalado.
- Reinstalação/relink só pode reanexar fontes por repository_key + packageName + sourceId; não pelo packageName isolado.

## 8. Migração SQLite e compatibilidade

A migration precisa ser planejada como reconstrução controlada, não como uma sequência de ALTERs improvisados:

1. Preflight: contar linhas, verificar referências, detectar colisões em variantes/fontes e guardar diagnóstico sem alterar dados.
2. Rebuild de \`extensions\` para remover UNIQUE(package_name) e criar UNIQUE(repository_id, package_name), preservando IDs e todas as colunas/índices/triggers.
3. Rebuild/índices de \`extension_source_variants\` para incluir repository_key na chave primária e preservar variantes sem FK.
4. Adicionar repository_key/repository_name em media_sources; backfill pelo join ainda confiável; criar índice de identidade por repositório/package/source/externalId.
5. Adicionar runtime_id único às extensões existentes; gerar valores distintos e persistentes.
6. Adicionar archived_at/estado do repositório e ajustar exclusão, listagem, reativação e FK semantics para não mover instalações/remover proveniência.
7. Atualizar triggers, queries sqlc, resolvers, importadores e relink para usar as novas chaves.
8. Executar foreign_key_check, comparar row counts e validar integridade de capítulos, downloads, progresso, pastas, history, trackers e sync.

O migrador atual já tem mecanismo especial para rebuild com foreign keys desativadas e validação posterior. A nova migration precisa entrar explicitamente nesse fluxo. Não alterar bancos reais manualmente nem usar a base do usuário como laboratório.

Linhas históricas sem repository_key não devem receber uma chave inventada. Um registro desconhecido é um estado válido, não um erro a ser “corrigido” por heurística.

## 9. Matriz obrigatória de aceitação

1. Dois índices diferentes publicam o mesmo packageName, sourceId e externalId; ambos aparecem e permanecem selecionáveis.
2. Instalar ambos, com APKs idênticos e depois com APKs diferentes; ambos carregam, pesquisam, abrem detalhes/capítulos e são atualizados/desinstalados sem afetar o outro.
3. Classloaders, arquivos, cache, preferências e locks permanecem isolados.
4. Duas variantes de idioma no mesmo APK continuam funcionando; sourceIds iguais em repositórios diferentes não colidem.
5. Arquivar um repositório não desativa as extensões instaladas nem muda sua origem; re-adicionar a mesma URL reativa o registro correto.
6. Fontes antigas com origem verificável recebem repository_key; fontes sem evidência continuam “origem não registrada”.
7. A janela de fontes e a biblioteca mostram extensão/repositório, inclusive para extensões removidas.
8. Moku Sync entre duas instalações com IDs locais diferentes resolve a mesma repository_key; source order, add/remove, split/merge, progresso, bookmarks e capítulos permanecem consistentes.
9. Um peer sem suporte v2 recebe bloqueio explícito quando a sessão precisaria transmitir essas chaves; nenhuma operação é descartada silenciosamente.
10. SQLite snapshot e \`.tachibk\` são testados; a importação ambígua nunca escolhe um repositório por conta própria.
11. Migrations partem de cópias de bancos anteriores, são idempotentes no startup e passam foreign_key_check com row counts preservados.

## 10. Ordem de implementação

1. Criar helpers puros de canonicalização/repository_key e codec source/chapter v2, com testes, sem tocar no banco.
2. Provar handshake/capabilities do Moku Sync e o isolamento real de dois classloaders com packageName igual. Se qualquer prova falhar, ajustar o desenho antes da migration.
3. Implementar migrations e queries do banco, preservando os IDs locais e adicionando chaves de repositório/runtime.
4. Atualizar serviços Tsunagu, cache, operações GraphQL e registry JVM.
5. Atualizar Moku: catálogo, grouping/dedupe, ações por Extension ID, filtros, preferências e exibição da proveniência.
6. Implementar negociação Sync v2 e compatibilidade v1 sem reescrever títulos já sincronizados.
7. Fechar backup/importação, cenários archive/re-add e a matriz integral de regressão.
8. Só considerar concluído após CI completo e testes integrados com dois repositórios reais de teste.

## 11. Não objetivos desta primeira entrega

- Deduplicação física de APKs idênticos.
- Trocar packageName dentro dos APKs ou modificar extensões de terceiros.
- Inferir que dois repositórios são mirrors pelo nome/host/conteúdo.
- Recuperar origem de registros históricos que já perderam a relação com o repositório.
- Suportar múltiplos APKs sideloaded com o mesmo packageName dentro da namespace local:sideload; isso é separado do requisito de repositórios remotos.

## 12. Critério de segurança do projeto

Nenhuma migration de produção começa antes de os helpers de identidade, o handshake de sync e a prova de classloader terem testes próprios. Nenhum dado do usuário é usado para validar a migration. Nenhum Setup é produzido por protótipo parcial. A implementação segue em blocos completos e só avança quando a etapa anterior prova que não quebra identidade, dados ou leitura.


## 13. Resultado da primeira auditoria de viabilidade (22/12/2026)

- O endpoint de peer `/api/sync/v1/peer/hello` já existe, mas responde apenas o node ID. O pairRequest/pairResponse e ExchangeRequest/ExchangeResponse atuais não carregam versão nem capabilities.
- Direção escolhida para negociação: o hello passa a anunciar capacidades públicas do protocolo; o cliente novo faz preflight antes de qualquer Exchange que possa enviar source keys v2. O ExchangeRequest também carrega as capacidades do chamador, para que o servidor novo possa recusar o envio de v2 a clientes antigos que iniciem a conexão. A recusa precisa ser explícita (idealmente HTTP 409) e sem aplicar/emitir operações v2. Se nenhum dado v2 existir, o sync v1 continua permitido sem exigir novo pareamento.
- O runner atual usa HTTPPeer diretamente em watchers e push; a implementação deve acrescentar uma verificação de capabilities antes do primeiro Exchange da sessão. O servidor também precisa validar as capabilities recebidas antes de incluir operações v2 na resposta; a proteção é bidirecional.
- O sandbox já cria um ChildFirstURLClassLoader novo por chamada de ExtensionLoader.load, com o JAR/APK como URL própria. A classe de uma extensão não presente no classpath do sistema pode ser definida independentemente por cada loader. A limitação confirmada é o ExtensionRegistry: maps pendingFiles/extensions/loadLocks/accessGates usam packageName; loadAll faz peekPackageName e sobrescreve a entrada; load() também registra por packageName. O trabalho principal será mudar a identidade no registry e nos nomes de arquivo/RPC, não substituir o mecanismo base de classloader.
- Foram adicionados três arquivos no Tsunagu, sem migration e sem alteração de runtime: `backend/internal/repository/identity.go` e `identity_test.go` implementam/testam a chave hash canônica; `sandbox/src/test/kotlin/tsunagu/loader/ChildFirstURLClassLoaderTest.kt` compila duas classes de mesmo FQCN em diretórios diferentes e verifica que os dois classloaders mantêm definições e valores separados.
- Commits da prova: helper `518a51ee`, teste Go `8ba9f241`, teste JVM `abe12eb9`. Actions push `51213081647` e PR `51213086101` estavam em andamento na última consulta (backend e sandbox); não declarar o teste aprovado até ambos terminarem.
- Nenhuma migration, mudança GraphQL, modificação de ExtensionRegistry ou operação de usuário foi executada neste bloco. O teste JVM prova isolamento de classloaders, não ainda coexistência ponta a ponta no registry; esse segundo teste depende da implementação de runtime_id.

## 14. Resultado da segunda auditoria: codec, handshake, registry e proveniência (23/12/2026)

### Provas aprovadas

- Codec source/chapter V2 implementado sem migration em `backend/internal/mokusync/key_v2.go`; tuplas JSON canônicas + Base64 URL-safe e validação de formato/campos. O Source ID e `repository_key` são componentes distintos, e a chapter key incorpora a source key completa.
- Testes de codec e capability detection passaram em push `51305778566` e PR `51305787142` no commit `c8c409f20c8ed68266c0a1ae295665067f562fb5`: backend build/vet/test, sandbox Gradle e cross-compile concluíram success.
- Handshake HTTP já é testado nos dois sentidos: Hello anuncia versão e capacidades implementadas, Hello legado continua legível, cliente faz preflight antes de enviar V2 e servidor rejeita V2 de peer sem capability. `supportedSyncCapabilities()` continua vazio, corretamente.
- Registry JVM agora tem prova ponta a ponta no próprio registry: dois artefatos byte-identical com o mesmo packageName carregam em runtime IDs distintos, fontes e classloaders diferentes; update/uninstall de um não fecha nem substitui o outro. Push `51305306371` e PR `51305316389` no commit `1f6f61a6007d9c804c570c360296a94a282ef67d`: backend, Gradle e cross-compile success.

### Resolução de proveniência — limite intencional

- `sourceIdentityForMediaSourceV2` só deriva a identidade quando a relação `media_sources.extension_id → extensions.repository_id → repositories.index_url` continua verificável e o packageName da fonte coincide com o da extensão.
- Linhas com `extension_id IS NULL` permanecem sem identidade V2, mesmo que ainda conservem packageName e legacy_source_id. A tabela ainda não persiste repository_key; atribuir origem a essas linhas sem evidência seria uma inferência proibida pela seção 7.
- Extensão movida para o repositório `local:sideload` só recebe a namespace reservada quando `apk_url` está vazio (sideload explícito). Extensão anteriormente remota mantém o apk_url antigo na operação `MoveInstalledExtensions`; nesse caso o helper não reclassifica a origem como sideload.
- Testes cobrem fonte remota ligada, package-less import, package+Source ID detached, extensão remota movida para sideload, sideload explícito e duas URLs de repositório diferentes com Source ID/external ID iguais produzindo chaves diferentes.
- O schema atual ainda impõe UNIQUE(package_name) global; por isso a coexistência de duas extensões com o mesmo packageName em dois repositórios só poderá ser exercitada após o rebuild da tabela `extensions`. O teste atual não finge que essa constraint já foi removida.

### Estado do candidato funcional

- Tsunagu SHA `c9634aa62ccbe26e919160f79ce600ae195b6985`: push Action `51306920321` — backend build/vet/test success, sandbox Gradle success, cross-compile ainda in_progress na última consulta.
- PR Action `51306934181` no mesmo SHA — backend build/vet/test success; cross-compile in_progress; sandbox falhou ao resolver Kotlin Gradle plugin/BOM 2.4.21 devido HTTP 429 do Maven Central após rate limit do GitHub Actions cache. O log não mostra falha de compilação/teste; o push do mesmo SHA passou Gradle.
- O job sandbox da PR `158495893702` não pode ser reexecutado enquanto o run pai continua em execução (GitHub respondeu 403 `workflow run containing this job is already running`). Quando o run pai terminar, repetir apenas esse job; não alterar código por causa de HTTP 429.
- Actions de documentação: Moku HEAD documental `6c03726d838bcea48fd41f35c43f7d2843ed66fd`, Action `51307610163` success em Svelte/TypeScript, traduções, unit tests e build de produção. Tsunagu docs PR `51307629458` continuava em progresso na última consulta.
- Branch Tsunagu permanece somente no fork, `work/windows-desktop`, PR #1 open/draft, sem merge. Nenhuma migration foi iniciada; nenhum Setup foi emitido; nenhum dado original de Suwayomi foi acessado/modificado.

### Próximo gate — rebuild SQLite sintético

1. Fechar push/PR no SHA `c9634aa...`; resolver o rerun isolado do sandbox PR se a conclusão final continuar limitada a HTTP 429.
2. Só então iniciar migration experimental em bancos sintéticos derivados de schemas reais, adicionando `repository_key`/`archived_at` a repositories, `runtime_id` e UNIQUE `(repository_id, package_name)` a extensions, `repository_key` à identidade de extension_source_variants, e `repository_key` nullable + `repository_name` snapshot a media_sources.
3. Fazer backfill SHA-256 em Go com `repository.RepositoryIdentityKey`, dentro do fluxo especial de rebuild do migrador; não tentar calcular SHA-256 em SQL. Preservar NULL quando a relação extension→repository já foi perdida ou a extensão foi movida sem evidência recuperável.
4. Preservar IDs locais, FKs, índices, triggers, variantes indisponíveis e dados de capítulos/progresso. Testar row counts, `PRAGMA foreign_key_check`, rollback e startup repetido usando bancos sintéticos antigos. Não executar em base real.
5. Atualizar sqlc/serviços/GraphQL/registry/cache após a migration. Só depois integrar V2 em capture/project. Manter a capability vazia até source/chapter/title-order/media-key read/write/projection e negociação bidirecional estarem completos.

## 15. Terceira auditoria: rebuild sintético, gatilhos e identidade do cache (23/12/2026)

### Prova de rebuild em SQLite sintético

- O teste backend/internal/db/repository_identity_v2_migration_test.go parte das migrations reais até 0040_require_source_package_provenance.sql e exercita um rebuild por migrateRebuild apenas em banco temporário de teste.
- O fixture cobre repositories(repository_key, archived_at), extensions(runtime_id, UNIQUE(repository_id, package_name)), extension_source_variants com chave primária composta nullable, e media_sources(repository_key nullable + repository_name snapshot).
- Os gatilhos criados dentro do teste isolam relink, remoção, reinstall e alteração de Source ID preferido por repository_key + package_name + source_id. Duas origens com packageName/Source ID iguais permanecem independentes.
- Provenance só é backfilled quando extension_id, repository_id e package_name continuam coerentes. Orphans, package divergente e extensões remotas transferidas para Sideloaded continuam sem repository_key. Sideload explícito exige namespace local e apk_url vazio.
- Também são testados colisão de URL canônica com rollback, row counts, foreign_key_check e rollback quando a validação de FK falha.
- O teste não registra migration de produção, não muda sqlc/serviços/GraphQL e não acessa bancos do usuário.

### CI do protótipo e do cliente

- Tsunagu commit 299135499f45db10993c295baddb6e5a9ef49d0e: push Action 51351670441 e PR Action 51351680963 concluíram success em backend build/vet/test, sandbox Gradle e cross-compile.
- Moku commit f01871439c2faa6c1ce53d38798a67234e1cdc70: Action 51352920487 concluiu success em Svelte/TypeScript, traduções, unit tests e build de produção.
- Moku agora atualiza/remove entradas do cache instalado por ID local da extensão, não packageName. IDs de variante rowID@sourceID são agrupados pela linha base. A mutação substitui/remove só o grupo da linha selecionada; outra linha com o mesmo packageName não é afetada.
- O fluxo Atualizar tudo deduplica por ID base e baixa no máximo uma vez por linha local, ainda que o catálogo tenha várias variantes de idioma. Testes cobrem packageName duplicado entre repositórios e múltiplas variantes de uma linha.

### Bloqueios que ainda impedem uma migration real

A reconstrução sintética validou o comportamento SQL proposto, mas não tornou as operações atuais compatíveis. A auditoria do código de produção encontrou:

1. Wrappers legados de install/update/uninstall/attach/resolve e o resolver GraphQL ainda podem procurar apenas por packageName. Precisam exigir exatamente uma correspondência e retornar erro explícito se houver ambiguidade; os caminhos novos devem operar por Extension ID.
2. UpsertExtension ainda usa ON CONFLICT(package_name); precisa usar a chave composta do repositório e preservar semântica de sideload sem takeover silencioso.
3. GetMediaSourceByIdentity e PersistExtensionVariants ainda usam packageName/Source ID sem repository_key persistido; as consultas, triggers de relink e writes devem ser convertidos de forma coordenada.
4. DeleteRepository atualmente move extensões instaladas para Sideloaded e apaga fisicamente o repositório. A operação precisa virar archive, mantendo instalações, variantes e provenance; AddRepository precisa canonicalizar/reusar a chave e reativar o registro arquivado.
5. runtime_id ainda não foi integrado ponta a ponta aos nomes de arquivo, cache mutável, locks, RPC e registry. ID local já corrige o cache Moku, mas não substitui o runtime_id persistente.

**Gate:** não criar nem registrar a migration de produção até esses contratos de API/serviço/query terem sido ajustados e testados. Depois disso, executar preflight e rebuild apenas em bancos sintéticos, com backfill/hash/UUID no migrador Go, preservação de IDs, índices, triggers, FK e row counts. supportedSyncCapabilities() continua vazio; nenhuma operação Sync V2 deve ser transmitida ainda.


## 16. Fundação de repository_key e archive em 0041 (23/12/2026)

Esta seção atualiza o status da terceira auditoria. A migration 0041 já está presente no branch, mas ainda não habilita extensões duplicadas por repositório.

### Schema e migração

- backend/internal/db/migrations/0041_repository_identity_foundation.sql adiciona repositories.repository_key e repositories.archived_at.
- backend/internal/db/db.go despacha essa migration para migrateRepositoryIdentityFoundation. O migrador calcula repository_key em Go usando repository.RepositoryIdentityKey, a mesma função consumida em runtime. O namespace local usa repository.SideloadRepositoryKey.
- O preflight calcula todas as chaves antes de atualizar qualquer linha. Se duas linhas antigas canonicalizarem para a mesma chave, a migration aborta com os dois IDs locais na mensagem; DDL, backfill e registro de schema_migrations revertem na mesma transação. Não há merge automático.
- A unique index idx_repositories_repository_key impede colisões novas depois do backfill.
- Tests em backend/internal/db/repository_identity_foundation_test.go cobrem backfill remoto/sideload, ausência de archive implícito, unique index, startup repetido/idempotência e rollback de colisão com schema intacto.

### Lifecycle e consultas

- Syncer.ensureRepository cria/reutiliza/reativa por repository_key. Re-adicionar URL equivalente retém o ID local; alterações de userinfo/credenciais não alteram a key, mas atualizam o index_url persistido.
- Syncer.DeleteRepository define archived_at de maneira idempotente; não move extensão instalada para Sideloaded, não remove fontes, não apaga a linha. O namespace Sideloaded é protegido contra archive.
- Queries e SQLC gerado filtram archived_at em GetRepository, GetRepositoryByURL, ListRepositories, UpdateRepositoryName e no catálogo/facetas de extensões. Installed-extension queries permanecem sem esse filtro para manter extensões instaladas utilizáveis.
- SQLC GetExtensionByPackageName retorna no-row quando packageName tem mais de uma correspondência, evitando escolher um proprietário arbitrário. A resolução compartilhada de compatibilidade dá erro explícito para os wrappers principais.
- repos_test.go foi atualizado para afirmar que um mirror não assume silenciosamente uma extensão instalada após o archive de seu proprietário.

### Evidência / CI

- HEAD de código e docs estava em 06715ef759a1440ba8fd6fd189f33c75717a26c2; push Action 51362977615 e PR Action 51362992638 estavam queued na última verificação. Portanto o novo conjunto ainda não está aprovado pelo CI.
- A base anterior de lookup legado (50ec91d71ef3ca736d237938ef94868518a1d91c) passou backend build/vet/test, Gradle e cross-compile no push e PR 51356424019/51356432221.
- A prova anterior de rebuild sintético (299135499f45db10993c295baddb6e5a9ef49d0e) passou em push e PR 51351670441/51351680963.

### Limite e sequência obrigatória

A migration 0041 persiste apenas a identidade dos repositórios e o timestamp de archive. A tabela extensions ainda tem UNIQUE(package_name); portanto a mesma packageName não pode ainda existir simultaneamente em dois repositórios.

O próximo rebuild deverá:
1. reconstruir extensions com runtime_id persistente e UNIQUE(repository_id, package_name);
2. reconstruir extension_source_variants com chave (repository_key, package_name, source_id), mantendo a proveniência histórica desconhecida nula;
3. adicionar repository_key nullable e repository_name snapshot em media_sources, com backfill apenas por relações verificáveis;
4. substituir UpsertExtension/UpsertSideloadedExtension, source lookups, triggers de relink/removal e GraphQL/services para a identidade composta;
5. integrar runtime_id a caminhos de arquivo, cache, locks, RPC e ExtensionRegistry;
6. repetir os testes sintéticos de IDs, row counts, FKs, archive/re-add, rollback, colisões e startup repetido.

supportedSyncCapabilities() permanece vazio. Não ocorreu merge, Setup, aplicação em banco de dados do usuário ou alteração de dados Suwayomi.


## 17. Proteção de sincronização concorrente e gates dos títulos/backup (23/12/2026)

### Correção de corrida e deadlock

- A primeira guarda serializava syncFetchedRepository e applyRepoIndex separadamente e introduziu aquisição duplicada do mesmo mutex. TestSyncAllRepositoriesFetchesIndexesConcurrentlyAndPreservesOrder detectou timeout após liberar os quatro fetches.
- O commit 0d701909b4d75724296bf5322462416e26d1f9d4 centraliza a exclusão mútua em applyRepoIndexForSnapshot: uma única aquisição valida repository ativa, compara index_url com o snapshot do fetch e aplica todos os upserts/touch dentro da mesma seção crítica.
- Chamadas diretas de applyRepoIndex também passam por applyRepoIndexForSnapshot, com validação de archive. AddRepository e SyncRepository/SyncAllRepositories passam pelo caminho snapshot-aware.
- Resultado PR Action 51366288851: backend build/vet/test, sandbox Gradle e cross-compile success. Push Action 51366282556: backend build/vet/test e Gradle success, cross-compile in_progress na última consulta.
- O teste canonical re-add verifica atualização das credenciais/URL persistida sem alterar repository_key nem ID local. Respostas vindas do URL anterior são descartadas.
- O rebuild sintético agora testa a distinção entre extensão remota legada transferida para Sideloaded (APK URL preservada; repository_key permanece NULL) e sideload explícito (APK URL vazio; namespace local).

### Gates que ficaram mais claros na auditoria do caminho de títulos e restore

- titles.Key, SplitKey, media_sync_aliases e sync_key usam packageName + externalID no protocolo legado. A mudança para SourceKey V2 deve preservar chaves/aliases v1 já emitidos; não fazer conversão retroativa sem evidência.
- titles.ForSource/Store.Attach fazem fallback de GetMediaSourceByIdentity por packageName + externalID + legacy_source_id. Essa busca precisa incluir repository_key quando conhecida e manter imports sem provenance em estado não atribuído quando houver duplicidade.
- titles.remote.AttachIdentityTx ainda procura extensão por packageName para operações remotas do Moku Sync legado. O wrapper deve resolver apenas quando a correspondência for única; para V2, receber identidade composta.
- backup/restore.go restaura a propriedade da extensão com temporárias restore_media_ext contendo somente packageName e atualiza media.extension_id por esse valor. Na nova schema, mapear por repository_key + packageName; se o snapshot antigo não tiver repository_key e o packageName for ambíguo, não atribuir extensão.
- PersistExtensionVariants, extension_source_variants e sqlcgen/extension_source_variants.go ainda usam packageName + sourceId; todos precisam ser atualizados em conjunto com os gatilhos de relink e as queries de variantes.
- runtimeExtensionBaseID/sandboxExtensionID ainda derivam ext-{database ID}; runtime_id UUID está apenas no protótipo sintético. A integração do UUID ao registry/JVM/artefatos/cache/RPC permanece obrigatória antes de remover a unicidade global.

### Limites

A migration 0041 só persiste a identidade dos repositórios e o archive. extensions.package_name continua globalmente único. O codec e handshake Sync V2 permanecem sem capability habilitada. PR #1 permanece draft, base main, sem merge.


## 18. Fechamento CI da fundação e novos gates para identidade composta (23/12/2026)

### CI e proteção de sincronização

- Tsunagu commit 0d701909b4d75724296bf5322462416e26d1f9d4: push Action 51366282556 e PR Action 51366288851 concluíram success em backend build/vet/test, Gradle e cross-compile.
- A corrida entre fetch e archive/reativação é coberta por applyRepoIndexForSnapshot, que mantém uma única aquisição de repositoryAddMu durante active-state/URL check e SQLite writes.
- A tentativa anterior de bloquear syncFetchedRepository e applyRepoIndex separadamente causou mutex recursivo e timeout no teste SyncAllRepositories. A correção removeu a aquisição externa; o fetch mantém concorrência e as escritas continuam ordenadas.
- Re-add com URL canonicamente igual pode trocar userinfo/credenciais sem alterar repository_key ou ID local. Fetches iniciados com index_url antigo são descartados.
- Os triggers sintéticos também excluem extensões remotas transferidas para local:sideload com apk_url não vazio; somente sideload explícito recebe a chave reservada.

### Novas dependências descobertas no código de produção

1. Extension variants: PersistExtensionVariants e sqlcgen/extension_source_variants.go identificam variantes por packageName/sourceId e não persistem repository_key; a tabela deve ser reconstruída com chave composta e nullable provenance apenas para rows sem evidência.
2. Source lookup: titles.ForSource/Store.Attach fazem fallback por GetMediaSourceByIdentity(packageName, externalID, legacy_source_id). O novo lookup deve preferir repository_key quando conhecido; backup antigo ambíguo deve permanecer não atribuído.
3. Title Sync identity: titles.Key, SplitKey e media_sync_aliases são packageName + externalID. A chave v1 existente precisa continuar reconhecível. SourceKey V2 deve existir separadamente, incorporando repository_key e demais campos do codec; não reescrever sync_key histórico.
4. Remote sync: titles.remote.AttachIdentityTx tenta resolver por packageName e GetExtensionByPackageName. Caminhos legados devem exigir correspondência única; chamadas v2 precisam carregar identidade composta.
5. Backup restore: backup/restore.go usa restore_media_ext(packageName) e remapeia media.extension_id apenas por packageName; também reusa repositories por index_url literal. Na nova schema, usar repository_key + packageName e chave canônica para mapear; sem repository_key em backup legado, nunca escolher uma linha ambígua.
6. Upserts/triggers: ON CONFLICT(package_name) permanece em UpsertExtension/UpsertSideloadedExtension; source variants, GetMediaSourceByIdentity, triggers de relink/removal e preferência devem usar o novo escopo do repositório.
7. Runtime: runtimeExtensionBaseID/sandboxExtensionID continuam derivados do ID numérico SQLite ext-{id}; runtime_id UUID ainda não está no schema real. Integrar no backend, arquivo/cache/locks/RPC e ExtensionRegistry antes de remover a constraint global.

**Gate:** a fundação 0041/archive está aprovada, mas duplicidade de packageName continua bloqueada. Manter supportedSyncCapabilities() vazio. Não emitir Setup nem aplicar migration composta até os contratos acima e os testes sintéticos completos passarem.


## 19. Restore de backup alinhado à identidade canônica (23/12/2026)

- restore_media_ext agora captura packageName e repository_key a partir da relação verificável media.extension_id → extensions.repository_id → repositories.
- Ao adotar o backup, repositories do dispositivo atual são copiados com sua chave já migrada. Repositórios do backup só são reintroduzidos se a chave canônica não existir, e o insert inclui repository_key/archived_at.
- Extensões do backup mapeiam ao registro local por repository_key, não por igualdade textual de index_url. O index_url atual (incluindo credenciais) do dispositivo não é substituído por uma URL antiga do backup.
- media.extension_id é reconstruído priorizando a combinação repository_key + packageName. Enquanto a constraint global UNIQUE(package_name) ainda existe, um fallback legado pode usar packageName se ele identificar exatamente uma linha; se houver duplicidade sem correspondência de chave, extension_id fica sem atribuição.
- O código de restore mantém NOT EXISTS global(package_name) para o schema 0041 atual. Ao migrar extensions para UNIQUE(repository_id, package_name), essa condição precisa ser estreitada ao repositório exato; o fallback legado deve continuar recusando packageName ambíguo.
- Testes cobrem reuso de repositório com URL textual diferente, credenciais atuais, IDs/estado local preservados, remapeamento de títulos e repositórios com repository_key não nula.
- CI do commit 9ca8a7de6114d9273a47c00f697c13e98f2b2dcf: push 51372554537 e PR 51372567750 concluíram success em backend build/vet/test, sandbox Gradle e cross-compile.

**Limite:** o restore agora respeita a base 0041; não implementa ainda restore composto completo para múltiplas extensões de mesmo package em repositórios diferentes (depende de 0042). supportedSyncCapabilities() segue vazio.


## 20. Ownership consistente nas variantes e fontes projetadas (23/12/2026)

- `ListSourcesOfTitles` valida que `extensions.package_name` corresponde a `media_sources.package_name`; a variante também deve ter o mesmo package. Para fonte sem `extension_id`, só é permitido o fallback quando há uma única extensão com aquele package e a variante aponta para a mesma linha. Ambiguidade ou divergência não duplica a fonte nem reutiliza idioma/ícone de outra origem.
- `ListExtensionSourceVariants`, `GetExtensionSourceVariantByExtensionID` e `MarkExtensionSourceVariantsUnavailableByExtensionID` verificam a correspondência entre ID local e package. Uma variante inconsistente não é exibida nem modificada como se pertencesse à extensão.
- `UpsertExtensionSourceVariant` faz o owner check em `INSERT ... SELECT`, evitando uma consulta adicional por variante. ID/package divergentes retornam `ErrExtensionSourceVariantOwnerMismatch` e não gravam.
- Os métodos legados por package/source continuam sem selecionar ou modificar arbitrariamente variantes quando packageName é ambíguo. Os testes sintéticos cobrem package duplicado em dois repositórios, variante inconsistente, fallback sem provenance, escrita inválida e caminho válido.
- Código no HEAD `a6212fded9244b92cdf14319cef5eee819d8879f`. Push `51405398131` e PR `51405408492`: backend build/vet/test e Gradle success; cross-compile ainda in_progress na última consulta. Não declarar CI integral verde antes da conclusão dos dois.
- Limite: a tabela `extensions` ainda tem `UNIQUE(package_name)`; variants ainda usam PK global `(package_name, source_id)`. Nenhuma duplicidade foi liberada, nenhuma 0042 criada/aplicada, capability Sync V2 vazia, sem Setup/merge ou acesso aos dados reais do Suwayomi.

Próximo passo após o CI: persistir repository_key em variants/media_sources e migrar consultas, triggers, titles/aliases, restore e runtime_id para identidade composta em um bloco integrado. Só então preparar rebuild 0042 em SQLite sintético.



## 21. CI completo da proteção de ownership de variantes (23/12/2026)

- Tsunagu code HEAD `a6212fded9244b92cdf14319cef5eee819d8879f`: Push Action `51405398131` e PR Action `51405408492` concluíram success.
- Ambos passaram backend build/vet/test, sandbox Gradle e cross-compile de Windows amd64/arm64, macOS amd64/arm64 e Linux amd64/arm64.
- Os testes incluem fallback de ListSourcesOfTitles com provenance ausente/ambígua, package divergente com extension_id apontando para outra linha, List/Get/Mark por ID com owner check, legacy lookup/mutations fail-closed e upsert que recusa uma variante cujo ExtensionID não pertence ao package sem gravar.
- A projeção e as queries agora falham fechadas perante package/owner inconsistente, sem alterar a chave histórica v1 dos títulos.

O gate principal permanece: `extensions.package_name` ainda é UNIQUE globalmente e `extension_source_variants` ainda usa identidade package/source global. Não criar 0042 nem habilitar Sync V2 até repository_key persistida em variants/media_sources, títulos/aliases/restore e runtime_id estarem integrados. PR #1 permanece draft sem merge; sem Setup ou migration aplicada a banco real; dados originais do Suwayomi não foram acessados/modificados.
