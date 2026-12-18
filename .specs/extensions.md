# Extensões programáveis do Parallax7

**Estado** — etapas 1 a 3 implementadas na v0.3.0 · **Base** — v0.2.0 · **Data** — 2026-12-17

A aplicação que inicia o Parallax7 deve poder definir o que pode sair do harness, o que pode voltar e como tratar uma operação bloqueada. As regras são módulos WebAssembly carregados pelo próprio gateway. Uma equipe deve conseguir escrever uma regra em qualquer linguagem que compile para um módulo Wasm e siga o contrato, e usá-la sem recompilar o gateway.

Os requisitos de produto e as garantias de execução abaixo orientam a implementação. O contrato implementado, com configuração, exports, envelope e resultados, está em [docs/extensions.md](../docs/extensions.md). A seção 12 registra o que ficou para depois.

## 1. Escopo e compatibilidade

A aplicação hospedeira escolhe módulos, ordem, escopo, políticas de falha, permissões e capacidades. Os módulos contêm as regras de negócio. O gateway em Go controla o fluxo, executa os módulos em sandbox e garante os limites definidos pela aplicação.

- Uma extensão pode observar, transformar, bloquear com erro escolhido ou responder localmente, inclusive com sucesso. Pode participar de apenas uma etapa.
- Os hooks cobrem HTTP comum e qualquer resposta ou requisição em stream: SSE, NDJSON, WebSocket nos dois sentidos e, como último recurso, blocos brutos de qualquer outro corpo progressivo. Só há interceptação do tráfego efetivamente enviado ao gateway.
- Sem extensões, preservar os comandos, destinos, comportamento de streaming, autenticação, erros e testes atuais. Sem inicializar o runtime Wasm, processar JSON ou copiar o corpo nesse caminho.
- A primeira versão trabalha com o formato nativo de cada API. A aplicação pode atender APIs diferentes sem obrigar todas a usar o mesmo modelo de mensagens.
- O gateway continua um binário estático sem CGO para as cinco plataformas publicadas.
- Fora do escopo inicial ficam interceptação TLS, redirecionamento global de tráfego, políticas de preço ou conteúdo embutidas, registro ou instalação automática de módulos, recarga sem reinício e migração automática de credenciais entre provedores.

## 2. Responsabilidades e limites

| Componente | Responsabilidade |
| --- | --- |
| Aplicação hospedeira | Iniciar e parar o gateway, fornecer configuração confiável, escolher módulos e conceder permissões e capacidades |
| Core Go | Resolver rotas, selecionar participantes, ordenar chamadas, controlar estado, cancelamento, limites e falhas |
| Adaptadores de transporte | Ler e escrever HTTP, enquadrar SSE, NDJSON, blocos e mensagens WebSocket, controlar o momento de envio dos headers |
| Runtime Wasm | Compilar módulos, manter instâncias, invocar exports, aplicar memória e prazo, expor apenas as capacidades concedidas |
| Módulo de extensão | Implementar hooks como exports e devolver resultados no envelope versionado, em qualquer linguagem |

Manter uma arquitetura hexagonal mínima. O núcleo do pipeline depende de uma porta de execução e de tipos próprios para contexto, etapa e resultado. O runtime Wasm é um adaptador dessa porta. O núcleo deve ser testável com extensões em memória escritas em Go, sem compilar módulos.

Na base atual, [main.go](../cmd/parallax7/main.go) monta os destinos fixos e o listener, [gateway.go](../internal/gateway/gateway.go) seleciona o backend e [proxy.go](../internal/gateway/proxy.go) monta o reverse proxy. Manter a seleção da rota antes das extensões. Interceptar a requisição antes do envio ao upstream e a resposta antes de escrever no cliente. Avaliar um wrapper de transporte HTTP para essas fronteiras. Preservar o caminho direto de upgrade quando nenhuma regra precisar de mensagens WebSocket.

O identificador da rota indica o destino, não identifica com segurança a aplicação cliente. Se uma regra depender de workspace, usuário ou harness, a aplicação precisa fornecer uma associação confiável, por exemplo uma instância isolada do gateway por sessão. Um header arbitrário do cliente não concede privilégios.

## 3. Registro e experiência de uso

A aplicação inicia o binário com `-config` apontando para um arquivo JSON. A configuração vira um plano de execução imutável. Uma requisição usa a mesma versão desse plano até terminar. Mudanças exigem reinício na primeira versão.

Exemplo de configuração proposta. Os valores de tempo e tamanho são ilustrativos.

```json
{
  "version": 1,
  "port": 0,
  "readyFile": "/tmp/parallax7-ready.json",
  "limits": {
    "bodyBytes": 8388608,
    "messageBytes": 262144,
    "maxInFlight": 32
  },
  "extensions": [
    {
      "id": "context",
      "module": "./extensions/context.wasm",
      "sha256": "<hash do módulo>",
      "priority": 10,
      "match": {"routes": ["openai"], "methods": ["POST"], "paths": ["/v1/responses"]},
      "hooks": ["onRequestBody", "onMessage"],
      "framings": ["sse", "websocket"],
      "permissions": ["request.body.read", "request.body.write", "response.message.read", "response.message.write"],
      "config": {"model": "gpt-5.5"},
      "limits": {"timeoutMs": 50, "memoryMiB": 64, "instances": 4},
      "failurePolicy": "open"
    },
    {
      "id": "access",
      "required": true,
      "module": "./extensions/access.wasm",
      "priority": 20,
      "match": {"routes": ["openai"]},
      "hooks": ["beforeSend"],
      "permissions": ["request.body.read", "respond"],
      "capabilities": {"fetch": {"hosts": ["127.0.0.1:4310"]}},
      "limits": {"timeoutMs": 300},
      "failurePolicy": "closed"
    }
  ]
}
```

- Exigir IDs únicos, versão compatível, módulos legíveis, hash conferido quando informado, prazos positivos e combinações válidas de hooks, permissões, framings e capacidades. Compilar todos os módulos e conferir os exports antes de aceitar tráfego. Rejeitar configuração inválida com erro claro.
- Os hooks efetivos são a interseção entre os exports do módulo e a lista da configuração. Um hook configurado sem export é erro. Um export não configurado não é chamado.
- As condições de categorias diferentes são cumulativas. Dentro de uma lista basta uma correspondência. Categoria omitida aceita qualquer valor. Lista vazia é erro. Usar caminho exato sem prefixo da rota nem query. Especificar a representação escapada usada pelo roteador e testar caminhos ambíguos. Regras obrigatórias de segurança devem cobrir toda a rota quando houver aliases.
- Selecionar os participantes pelos metadados originais. O módulo pode avaliar modelo e conteúdo durante o hook. Mudanças de payload não removem participantes. Destino, método e caminho ficam fixos na primeira versão.
- A aplicação concede permissões e capacidades explicitamente. O módulo não pode ampliá-las. Leitura e escrita são independentes. Hooks não declarados não recebem dados. Um import de capacidade não concedida faz o módulo falhar na carga, não em produção.
- Preservar a porta padrão 7878. Aceitar porta 0 para o sistema escolher uma porta disponível. Escrever o endereço efetivo em `readyFile` só quando todos os módulos estiverem compilados e o listener aceitando conexões. O listener de inferência continua restrito a loopback.

### Módulo de extensão

Cada hook é um export do módulo com o tipo `(ptr, len) -> i64`. O gateway escreve o envelope JSON na memória do módulo, chama o export e lê um único resultado, também em JSON. Não há SDK nem framework obrigatório. Qualquer linguagem que exporte funções e manipule a própria memória linear serve. A documentação traz um exemplo completo em Go e o módulo de testes implementa todos os hooks.

A configuração específica de cada módulo é privada dele e lida pela função do host `config_read`. Quando a regra depender do estado vivo da aplicação, como permissões do workspace, a aplicação expõe um endpoint local e concede `fetch` restrito a esse host.

## 4. Hooks, ciclo de vida e ordem

Construir uma lista por requisição em ordem crescente de prioridade, com desempate pela ordem de registro. Prioridade omitida vale zero. Executar uma etapa inteira antes da seguinte. Na ida, A → B → C. Na volta, C → B → A. Cada callback recebe o resultado já aplicado do anterior. Não executar mutações concorrentes sobre a mesma unidade de dados.

| Hook (export) | Momento e dados | Efeito permitido |
| --- | --- | --- |
| `onRequest` (`on_request`) | Rota resolvida, antes de ler o corpo | Observar, editar headers permitidos, responder |
| `onRequestBody` (`on_request_body`) | Corpo completo dentro do limite | Substituir, aplicar patch, responder |
| `beforeSend` (`before_send`) | Última fronteira antes de chamar o provedor | Inspecionar o resultado final autorizado, liberar ou responder |
| `onUpgrade` (`on_upgrade`) | Pedido de upgrade WebSocket, antes de contatar o provedor | Observar, editar headers e subprotocolos permitidos, recusar com HTTP |
| `onResponse` (`on_response`) | Status e headers recebidos, antes de enviá-los ao harness | Editar status e headers permitidos, responder |
| `onResponseBody` (`on_response_body`) | Resposta não-stream completa, ainda retida | Substituir, aplicar patch, responder |
| `onMessage` (`on_message`) | Unidade de stream completa, em qualquer direção e framing | Observar, substituir, aplicar patch JSON, descartar, emitir ou abortar |
| `onStreamEnd` (`on_stream_end`) | Fim de um stream numa direção, antes de fechar a escrita | Emitir unidades finais ou abortar |
| `onError` (`on_error`) | Falha de transporte, execução ou protocolo | Observar e, quando permitido, fornecer resposta de recuperação |
| `onComplete` (`on_complete`) | Fim normal, inclusive resposta sintética ou HTTP 4xx/5xx completo | Observar resultado, uso disponível e tempos |
| `onClose` (`on_close`) | Encerramento normal, cancelamento ou falha terminal | Limpar estado e observar o motivo |

`beforeSend` é uma etapa de validação final somente para leitura. Assim uma regra posterior não altera um payload que outra regra já autorizou. Uma política que precisa ver o último conteúdo de volta deve ocupar a última posição de execução na volta.

### Unidades de stream

`onMessage` é o mesmo hook para todo tráfego progressivo. A unidade informa `direction` (`request` ou `response`), `framing`, sequência e os campos do enquadramento. A configuração filtra por framing e, em SSE, por tipo de evento, para que um módulo não seja chamado em eventos que não usa.

| Framing | Quando | Unidade entregue |
| --- | --- | --- |
| `sse` | `text/event-stream`, com parâmetros | Evento completo com `event`, `id`, `retry`, `data` e representação original |
| `ndjson` | `application/x-ndjson`, `application/jsonl` ou equivalente configurado | Uma linha JSON completa |
| `websocket` | Conexão após o 101, nos dois sentidos | Mensagem completa de texto ou binária, já reagrupada |
| `chunk` | Qualquer outro corpo progressivo, só quando o módulo pede | Bloco bruto como lido, sem garantia de fronteira semântica |

Um corpo é tratado como stream quando o framing é reconhecido ou quando um módulo pede `chunk` para aquela rota. Caso contrário vale o corpo completo. `onResponseBody` nunca consome um stream reconhecido, porque o stream pode não terminar.

### Contexto e isolamento

- Usar um ID opaco gerado pelo gateway por requisição. Para WebSocket, incluir ID de conexão, direção e sequência por mensagem. Não interpretar uma conexão como um único turno de modelo.
- Expor rota, protocolo, etapa, prazos, direção, origem da resposta e dados permitidos. Preservar separadamente os metadados originais usados para seleção.
- Cada módulo possui estado privado por requisição, guardado pelo gateway e entregue no envelope como `state`. O resultado pode devolver o novo estado, com tamanho limitado. Por exemplo, um módulo pode guardar um mapa de marcadores na ida e restaurá-los nos eventos da volta. Esse estado nunca vai para outro módulo.
- Instâncias Wasm são reutilizadas entre requisições. Variáveis globais do módulo não são estado por requisição, e o contrato documenta isso. Instância dedicada por requisição fica para quando houver um caso real.
- Estado entre requisições pertence à aplicação, via `fetch`, ou a uma capacidade futura de armazenamento. Comunicação entre módulos fica fora da v0.3.0. Quando existir, exigirá metadados explicitamente autorizados, com namespace e tamanho limitado.
- Limpar o estado no encerramento mesmo após falha do módulo. O gateway agenda `onClose` uma única vez para cada participante ativo.

### Respostas antecipadas

O primeiro resultado terminal encerra a etapa. Um bloqueio na ida não contata o provedor. Se a resposta já estiver em andamento no upstream, cancelar a leitura e encerrar o corpo. Uma resposta sintética carrega origem, status final, headers e bytes no formato esperado pelo harness.

No desenho inicial, `respond` é terminal e pula os demais hooks de transformação, inclusive os da volta. Executar os observadores de conclusão e fechamento. Isso impede recursão e reescrita acidental de bloqueios, mas também permite que um cache pule verificações posteriores. Só conceder `respond` a módulos confiáveis. Para políticas obrigatórias, separar a capacidade de negar com 4xx/5xx da de responder com sucesso e ordenar as verificações antes de qualquer cache. Rejeitar na configuração combinações que permitam contornar uma política obrigatória.

## 5. Contrato de resultados

Cada chamada devolve um único resultado. O gateway valida permissões, operação, etapa, tamanho e consistência antes de aplicar qualquer mudança. Uma mutação rejeitada não deixa alterações parciais.

| Resultado | Semântica |
| --- | --- |
| `continue` | Preservar os dados atuais, sem serializar novamente |
| `replace` | Substituir a unidade atual autorizada, como corpo ou mensagem. Em hooks de headers, `headers` define valores e `removeHeaders` remove nomes editáveis |
| `patch` | Aplicar [JSON Patch, RFC 6902](https://www.rfc-editor.org/rfc/rfc6902) ao documento JSON atual, de forma atômica |
| `respond` | Produzir uma resposta HTTP final antes do envio dos headers finais |
| `drop` | Remover apenas a unidade de stream atual |
| `emit` | Substituir a unidade por uma sequência ordenada, incluindo o original explicitamente se desejado |
| `abort` | Cancelar o upstream e terminar o fluxo ativo com motivo seguro |

Os itens emitidos percorrem apenas os participantes restantes da etapa. Limitar quantidade e bytes acumulados por unidade original para impedir expansão ilimitada. Não permitir que um módulo processe recursivamente os próprios itens.

Em HTTP, preservar headers repetidos e bytes originais quando não houver edição. Proteger Host, autenticação, framing e headers de conexão. Após alteração, recalcular ou remover comprimentos, validadores e digests afetados. Respeitar respostas sem corpo, como HEAD, 204 e 304. Rejeitar status ou headers inválidos e combinações incompatíveis com o transporte.

O autor define o erro entregue ao cliente. Por exemplo, uma regra pode devolver 429 com `Retry-After` e um corpo JSON compatível com o provedor. O gateway não deve presumir que o mesmo envelope serve para todas as APIs. O envelope distingue corpo de texto, JSON e bytes. Um erro do provedor, como HTTP 429, segue a cadeia normal de resposta.

### Precedência de políticas obrigatórias

A aplicação marca verificações de acesso obrigatórias com `required: true`. Elas precisam de `failurePolicy: "closed"` e só podem observar, continuar ou negar. O plano ordena verificações obrigatórias de `beforeSend` antes dos demais callbacks dessa etapa. Se existirem, só permitir respostas sintéticas de sucesso na mesma etapa após a conclusão de todas elas. Uma regra de acesso que precisa do corpo final deve usar essa etapa. Uma resposta de sucesso antecipada em `onRequest` ou `onRequestBody` fica proibida nesse plano.

A permissão `respond` permite erros 4xx/5xx. Exigir também `respond.success` para sucesso 2xx, inclusive ao recuperar falhas ou converter um erro upstream em sucesso. Redirecionamentos sintéticos ficam fora da primeira versão. Se uma política obrigatória de saída exigir inspeção da resposta, proibir sucesso sintético que a contorne até que exista uma cadeia segura para essa resposta. Checar o plano na inicialização e o resultado efetivo em execução. Uma negativa explícita nunca é convertida em sucesso por `onError` ou pela política de falha aberta.

## 6. HTTP e streaming

### Caminho direto e retenção

Sem hook interessado no corpo, encaminhar bytes progressivamente. Um hook só de headers não deve obrigar a carregar o corpo. Se uma regra exigir o corpo completo, reter apenas aquela direção, com limite aplicado mesmo sem Content-Length. Ler no máximo o necessário para detectar excesso. Nunca repassar um prefixo antes da decisão de uma política obrigatória.

Se o corpo estiver codificado, preservar os bytes no caminho direto. Para transformações, negociar uma codificação suportada ou recusar o processamento conforme a política de falha. Limitar também o tamanho após descompressão. Em falha aberta, só continuar se ainda for possível reproduzir integralmente os bytes originais daquela etapa. Não gerar uma mistura de prefixo transformado e restante original.

### Streams enquadrados

1. Separar unidades pelo enquadramento, nunca pelo bloco de leitura TCP. Em SSE, tratar CRLF, campos repetidos, comentários, identificadores e múltiplas linhas de dados. Em NDJSON, aceitar a última linha sem quebra final.
2. Preservar comentários de keepalive, marcadores de fim e eventos desconhecidos sem alteração quando nenhum módulo os tratar. Reescrever apenas unidades alteradas.
3. Aplicar a cadeia em ordem, escrever e liberar cada unidade pronta sem aguardar o fim. Se o cliente ficar lento, limitar a fila e desacelerar a leitura do upstream. Propagar cancelamentos imediatamente.
4. Um filtro que depende de várias unidades usa o estado por requisição e retenção limitada. Por exemplo, uma credencial pode vir dividida entre dois eventos. O gateway não promete recuperar bytes já entregues.
5. Em `chunk`, o módulo recebe exatamente o que foi lido. Transformações que dependem de fronteiras são responsabilidade do módulo, com estado e retenção limitada.

Antes do envio dos headers finais é possível escolher o status HTTP. Após esse ponto, rejeitar `respond`. Se o módulo emitir uma unidade de erro válida para o protocolo, escrever e encerrar. Caso contrário, cancelar o fluxo sem inventar um envelope. Não sinalizar conclusão bem-sucedida após truncamento.

### WebSocket

Antes do upgrade, executar `onRequest` e `onUpgrade` e permitir recusa HTTP. Depois do 101, tratar mensagens completas de texto e binárias separadamente em cada direção. Reagrupar fragmentos com limite, manter a ordem em cada direção e permitir progresso simultâneo na direção oposta. Serializar escritas por destino. Propagar fechamento e manter frames de controle fora da cadeia de negócio.

Preservar subprotocolos. Negociar compressão apenas quando o adaptador puder processá-la com limites. Um módulo que exige inspeção de mensagens impede o uso de túnel opaco nessa rota. Se a capacidade estiver ausente e a regra for obrigatória, rejeitar o upgrade antes do 101. Após o upgrade, encerrar com código e motivo seguros ou emitir mensagem de erro específica do protocolo.

Uma política de conteúdo HTTP não cobre automaticamente mensagens WebSocket. O plano precisa declarar os framings cobertos. Uma rota protegida deve recusar transportes que permitam contornar suas regras.

### Formatos dos provedores

O modo bruto conserva campos desconhecidos, objetos de ferramentas, conteúdo multimodal e extensões específicas. Adaptadores semânticos futuros podem oferecer modelo, mensagens, chamadas de ferramentas, deltas e uso quando reconhecidos. Campos ausentes ficam indisponíveis. Nunca estimar consumo como se fosse dado confirmado. Ao editar, preservar tudo que o adaptador não controla. Não traduzir silenciosamente protocolos ou eventos.

## 7. Runtime WebAssembly

### Runtime e contrato

O gateway usa o [wazero](https://wazero.io), runtime Wasm em Go puro, sem CGO. Isso mantém os binários estáticos e a compilação cruzada do pipeline de release. O contrato é próprio e mínimo, para que qualquer linguagem o cumpra sem biblioteca do Parallax7:

- Exports: `memory`, `alloc(i32) -> i32`, `contract_version() -> i32` com valor 1, e um export `(i32, i32) -> i64` por hook configurado. O retorno empacota ponteiro e tamanho do resultado, e 0 significa `continue`. `_initialize` é chamado uma vez por instância quando existe.
- Imports do módulo `parallax`: `config_len`, `config_read`, `log`, e `fetch` com `fetch_read` só quando a configuração concede `fetch`. As respostas seguem o padrão "tamanho e depois leitura", sem reentrada no módulo.
- WASI preview 1 apenas com relógio e aleatoriedade. Sem sistema de arquivos, variáveis de ambiente, rede ou processos.

Alternativas descartadas:

- O [Extism](https://extism.org) traria PDKs prontos, mas acrescenta convenções e dependência sem ganho quando o contrato já é JSON em memória linear.
- O [Proxy-Wasm](https://github.com/proxy-wasm/spec) modela corpo em blocos para proxies, mas não eventos SSE nem mensagens WebSocket, e a especificação aparenta estar parada.
- O [http-wasm](https://http-wasm.io) cobre apenas middleware HTTP, sem streams enquadrados.
- O Component Model com WIT daria tipos fortes entre linguagens, mas o wazero não o suporta nativamente e os runtimes com suporte completo exigem CGO. A reavaliação fica para quando houver opção em Go puro.

### Envelope

- A entrada de cada export é um documento JSON com versão do contrato, hook, ID opaco, rota, dados autorizados e `state` privado. A saída é um único resultado da seção 5, com `state` opcional. Campos desconhecidos no resultado são erro.
- Dados textuais vão como `text` e bytes arbitrários como `base64`. Resultados também aceitam `json`. Os módulos só recebem o que as permissões liberam.
- O custo por evento com JSON ainda precisa ser medido em streams longos antes de avaliar outro formato.

### Carga e execução

1. Ler a configuração de fonte confiável. Conferir `sha256` quando presente. Compilar cada módulo uma vez na inicialização.
2. Conferir os exports exigidos, o tipo de cada hook e `contract_version`. Rejeitar import de capacidade não concedida.
3. Manter um pool de instâncias por módulo, limitado por `instances`. Uma instância processa uma chamada por vez. Quando o pool esgota, a chamada espera dentro do prazo do hook e depois segue a política de falha com 503.
4. Aplicar prazo por chamada com cancelamento do contexto do wazero e limite de memória por instância. Um trap, estouro de prazo ou memória descarta a instância e cria outra.
5. Publicar o endereço em `readyFile` só depois de todos os módulos compilados e do listener aberto. Qualquer módulo inválido impede a inicialização.

### Capacidades

| Capacidade | Uso |
| --- | --- |
| `config` | Configuração privada do módulo, sempre disponível |
| `log` | Log sanitizado, até 1 KiB por linha e 50 linhas por segundo |
| `fetch` | Requisição HTTP para hosts explicitamente permitidos, sem seguir redirecionamentos. Conta no prazo do hook |

`fetch` é a única saída do sandbox.

### Ciclo de vida

Em shutdown, parar novas admissões, aguardar operações em curso até o prazo, encerrar conexões com upgrade pelo cancelamento do contexto base e fechar os runtimes. Como não há processos externos, não há órfãos para limpar.

## 8. Falhas, recursos e privacidade

| Situação | Antes dos headers finais | Após início da resposta |
| --- | --- | --- |
| Regra devolve erro | Entregar status, headers e corpo escolhidos | Apenas abortar ou emitir erro compatível |
| Módulo falha em modo aberto | Continuar com última versão válida se íntegra | Continuar só quando a unidade atual puder ser preservada |
| Módulo falha em modo fechado | Erro local seguro, sem liberar a operação proibida | Cancelar upstream e encerrar o fluxo |
| Provedor indisponível | Preservar 502 atual, salvo recuperação explícita permitida | Encerrar sem repetir a chamada |
| Harness desconecta | Cancelar a operação e liberar recursos | Cancelar upstream, filas e chamadas |
| Observador de conclusão falha | Registrar falha operacional | Não alterar resultado entregue |

- Adotar falha fechada por padrão para hooks com poder de modificar ou bloquear. Exigir opção explícita de falha aberta. Falha aberta não desfaz transformações anteriores. Um módulo que falhou não volta a participar daquela operação.
- Diferenciar falha de execução de negativa deliberada. Para falhas locais, propor 503 para pool esgotado ou saturação, 504 para prazo esgotado, 413 para requisição excessiva e 502 para resposta upstream impossível de processar. Um resultado ilegal não é uma negativa válida.
- `onError` recebe uma descrição sanitizada, sem invocar recursivamente o participante que falhou. Recuperação só antes dos headers e sem violar políticas obrigatórias. `onComplete` e `onClose` têm prazos próprios e não podem modificar a resposta.
- Limitar bytes por corpo e unidade, expansão por transformação, memória e instâncias por módulo, chamadas simultâneas, fila, tempo por hook e orçamento acumulado. Separar o prazo de um hook do tempo total de geração do modelo.
- Ocultar por padrão Authorization, cookies, chaves em headers, parâmetros sensíveis e credenciais em URLs. Conceder acesso a campos sensíveis específicos apenas quando indispensável. Não registrar corpos, prompts, credenciais ou saída arbitrária de módulos.
- Registrar falhas de módulo por ID e hook, sem conteúdo. A opção `-metrics` registra duração, bytes, ocupação do pool, saturação, erros e operações de aborto por módulo, sem conteúdo nem IDs de requisições.
- O sandbox Wasm isola memória, arquivos, processos e rede. O módulo ainda vê os dados que as permissões liberam e pode usar `fetch` nos hosts concedidos. Tratar a escolha de módulos e capacidades como decisão de segurança da aplicação.

## 9. Plano de entrega

| Etapa | Entrega | Estado |
| --- | --- | --- |
| 1 | Núcleo do pipeline em Go, contexto, ordem, resultados, políticas obrigatórias, hooks HTTP e respostas locais | Entregue na v0.3.0 |
| 2 | Runtime Wasm: `-config`, porta 0 e `readyFile`, carga e validação de módulos, envelope v1, pool, limites e capacidades `config`, `log` e `fetch` | Entregue na v0.3.0 |
| 3 | Streaming amplo: `onMessage` para SSE, NDJSON, chunk e WebSocket nos dois sentidos, `onUpgrade` e `onStreamEnd` | Entregue na v0.3.0 |
| 4 | Adaptadores semânticos por provedor sob demanda | Futuro |
| 5 | Cache de compilação em disco, recarga sem reinício, comunicação entre módulos, Component Model se houver runtime Go puro | Futuro |

Manter o gateway utilizável a cada etapa. Só anunciar uma capacidade como suportada após validar seu comportamento com transporte real e um provedor simulado.

## 10. Testes de aceitação

| Caso | Evidência esperada |
| --- | --- |
| Sem extensões | Suite atual passa. Runtime Wasm não é inicializado. Caminhos escapados, query repetida, headers, corpos binários, SSE e upgrade preservados |
| Composição | A e B alteram um JSON em sequência. O provedor recebe o resultado combinado. Na volta, B executa antes de A |
| Escopo | Duas rotas e métodos distintos acionam apenas os participantes correspondentes, sem confiar na identidade alegada pelo cliente |
| Bloqueio | 403 com corpo definido pelo módulo chega ao harness. Contador de chamadas do provedor permanece zero |
| Cache | Hit devolve 200 sem upstream. Com verificação obrigatória negada, o cache nunca fornece o conteúdo |
| Mutação e recuperação | Patch inválido não aplica operações parciais. Falha aberta preserva a última versão válida. Falha fechada impede envio |
| Resposta HTTP | Transformar corpo, status e headers sem comprimento obsoleto. Preservar erro 429 e headers repetidos quando não alterados |
| SSE e NDJSON | Partir uma unidade em várias leituras, juntar várias numa leitura, CRLF, dados multilinha, linha final sem quebra. Primeira unidade chega antes do fim do upstream |
| Chunk | Corpo progressivo desconhecido chega ao módulo bloco a bloco e ao harness na mesma ordem |
| Emissão e descarte | Itens emitidos mantêm ordem, não retornam ao emissor e respeitam limites. Descartar uma unidade não encerra as demais |
| Erro tardio | Após primeiro byte, nenhum segundo status HTTP. Cancelamento e erro de protocolo ou fechamento observáveis |
| WebSocket | Mensagens fragmentadas, texto e binário nas duas direções. Ping, pong, fechamento e recusa antes do upgrade funcionam |
| Concorrência | Requisições simultâneas não compartilham estado, inclusive com instâncias reutilizadas. Testes com detector de corrida |
| Sandbox | Loop infinito estoura o prazo, alocação excessiva estoura a memória, import não concedido falha na carga, `fetch` fora da lista é negado. A instância é descartada e o gateway segue |
| Privacidade | Módulo sem permissão e logs não recebem segredos de teste, inclusive em query. Tentativas de trocar destino falham |
| Contrato | Um módulo compilado de Go padrão para `wasip1` cumpre o contrato sem biblioteca do Parallax7 |
| Regressão dos clientes | Executar Codex, Claude Code, OpenCode, Grok Build e Antigravity com credenciais fictícias e upstream local, no caminho direto e com extensão Wasm. Claude Code e Codex imprimem uma resposta SSE reescrita pelo módulo |
| Fuzzing | Enquadramento SSE e NDJSON independente da fragmentação, ida e volta de eventos e frames WebSocket, aplicação de resultados arbitrários e parser de configuração |

Antes de escolher limites padrão, medir latência p50/p95/p99, tempo até o primeiro evento, throughput, alocações e memória sob concorrência. Comparar a base sem extensões, pipeline vazio, observador de headers, transformação JSON e processamento por evento. Incluir cliente lento, corpo grande, pool esgotado e trap. Registrar hardware, carga e resultados antes de estabelecer orçamentos de regressão.

## 11. Questões abertas

1. O custo por evento do envelope JSON é aceitável em streams longos, ou será preciso outro formato ou filtros mais agressivos?
2. Reutilizar instâncias com estado no envelope é suficiente, ou alguma regra exige instância dedicada por requisição?
3. O `fetch` para um endpoint local cobre as regras que dependem do estado vivo da aplicação, ou será preciso uma capacidade de armazenamento atualizada pela aplicação?
4. Quais limites padrão são adequados após medir workloads reais?
5. Quais provedores justificam os primeiros adaptadores semânticos?

## 12. Diferenças em relação à proposta inicial

- O contrato Wasm é próprio e mínimo, sem Extism, e a linguagem do módulo é livre.
- A edição de headers usa `headers` para definir valores e `removeHeaders` para remover, em vez de substituir o conjunto inteiro.
- Uma política obrigatória que lê conteúdo bloqueia respostas 2xx que chegariam por um formato que ela não vê. Respostas de erro do provedor continuam passando.
- `onStreamEnd` vale para streams HTTP. Em WebSocket, o fechamento passa pela cadeia de controle sem hook.
- Ficaram para depois instância dedicada por requisição, comunicação entre módulos, cache de compilação em disco e recarga sem reinício.
- O [schema do envelope](../docs/wasm-contract.schema.json) descreve a estrutura. O gateway valida permissões e operações conforme o hook. As [medições locais](../docs/benchmarks.md) e os [testes de estresse](../docs/stress.md) documentam o custo com o módulo de teste.
