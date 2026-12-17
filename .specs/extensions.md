# Extensões programáveis do Parallax7

**Estado** — proposta para implementação futura · **Base** — v0.2.0 · **Data** — 2026-12-17

A aplicação que inicia o Parallax7 deve poder definir o que pode sair do harness, o que pode voltar e como tratar uma operação bloqueada. Uma equipe deve conseguir implementar compactação em Python, consultar permissões no próprio aplicativo TypeScript ou usar um executável Rust sem recompilar o gateway.

Os requisitos de produto e as garantias de execução abaixo orientam a implementação. Os nomes de APIs, formatos de configuração e detalhes de transporte são propostas. Os exemplos não funcionam na v0.2.0.

## 1. Escopo e compatibilidade

A aplicação hospedeira escolhe extensões, ordem, escopo, políticas de falha e capacidades. As extensões contêm as regras de negócio. O gateway em Go controla o fluxo, aplica os resultados e garante os limites definidos pela aplicação.

- Uma extensão pode observar, transformar, bloquear com erro escolhido ou responder localmente, inclusive com sucesso. Pode participar de apenas uma etapa.
- O pipeline cobre HTTP, respostas SSE e mensagens WebSocket nos dois sentidos. Só há interceptação do tráfego efetivamente enviado ao gateway.
- Sem extensões, preservar os comandos, destinos, comportamento de streaming, autenticação, erros e testes atuais. Sem dependência de runtime externo, processamento de JSON ou cópia integral do corpo nesse caminho.
- A primeira versão trabalha com o formato nativo de cada API. A aplicação pode atender APIs diferentes sem obrigar todas a usar o mesmo modelo de mensagens.
- Fora do escopo inicial ficam interceptação TLS, redirecionamento global de tráfego, políticas de preço ou conteúdo embutidas, instalação automática de plugins, execução de código não confiável e migração automática de credenciais entre provedores.

## 2. Responsabilidades e limites

| Componente | Responsabilidade |
| --- | --- |
| Aplicação hospedeira | Iniciar e parar o gateway, selecionar configuração confiável, definir regras, fornecer callbacks e serviços locais |
| Core Go | Resolver rotas, selecionar participantes, ordenar chamadas, controlar estado, cancelamento, limites e falhas |
| Adaptadores de transporte | Ler e escrever HTTP, SSE e WebSocket, enquadrar mensagens, controlar o momento de envio dos headers |
| Adaptador de execução | Invocar uma extensão, negociar capacidades, correlacionar resultados e propagar cancelamentos |
| SDK de extensões | Expor hooks, contexto, operações e erros tipados na linguagem da extensão |
| SDK cliente | Iniciar ou conectar ao gateway, registrar callbacks locais, obter endereço e acompanhar disponibilidade |

Manter uma arquitetura hexagonal mínima. O núcleo do pipeline depende de uma porta de execução e de tipos próprios para o contexto, a etapa e o resultado. Transportes e SDKs adaptam esses tipos. O núcleo não deve exigir processos, gRPC ou um servidor HTTP para testar uma sequência de regras. Cada novo adaptador deve atender a um caso real.

Na base atual, [main.go](../cmd/parallax7/main.go) monta os destinos fixos e o listener, [gateway.go](../internal/gateway/gateway.go) seleciona o backend e [proxy.go](../internal/gateway/proxy.go) monta o reverse proxy. Manter a seleção da rota antes das extensões. Interceptar a requisição antes do envio ao upstream e a resposta antes de escrever no cliente. Avaliar um wrapper de transporte HTTP para essas fronteiras. Preservar o caminho direto de upgrade quando nenhuma regra precisar de mensagens WebSocket.

O identificador da rota indica o destino, não identifica com segurança a aplicação cliente. Se uma regra depender de workspace, usuário ou harness, a aplicação precisa fornecer uma associação confiável, por exemplo uma instância isolada ou uma credencial local por sessão. Um header arbitrário do cliente não concede privilégios.

## 3. Registro e experiência de uso

Oferecer configuração declarativa para processos e registro programático para a aplicação. Ambas produzem o mesmo plano de execução imutável. Uma requisição usa a mesma versão desse plano até terminar. A primeira entrega pode exigir reinício para mudanças.

Exemplo de configuração declarativa proposta em JSON. Os valores de tempo e tamanho são ilustrativos.

```json
{
  "version": 1,
  "port": 0,
  "limits": {
    "bodyBytes": 8388608,
    "eventBytes": 262144,
    "maxInFlight": 32
  },
  "extensions": [
    {
      "id": "context",
      "command": ["bun", "./extensions/context.ts"],
      "priority": 10,
      "match": {"routes": ["openai"], "methods": ["POST"], "paths": ["/v1/responses"]},
      "hooks": ["onRequestBody"],
      "permissions": ["request.body.read", "request.body.write"],
      "timeoutMs": 150,
      "failurePolicy": "open"
    },
    {
      "id": "access",
      "required": true,
      "command": ["python3", "./extensions/access.py"],
      "priority": 20,
      "match": {"routes": ["openai"]},
      "hooks": ["beforeSend"],
      "permissions": ["request.body.read", "respond"],
      "timeoutMs": 300,
      "failurePolicy": "closed"
    }
  ]
}
```

- Exigir IDs únicos, versão compatível, comandos válidos, prazos positivos e combinações válidas de hooks, permissões e protocolos. Rejeitar configuração inválida antes de aceitar tráfego.
- As condições de categorias diferentes são cumulativas. Dentro de uma lista basta uma correspondência. Categoria omitida aceita qualquer valor. Lista vazia é erro. Usar caminho exato sem prefixo da rota nem query. Especificar a representação escapada usada pelo roteador e testar caminhos ambíguos. Regras obrigatórias de segurança devem cobrir toda a rota quando houver aliases.
- Selecionar os participantes pelos metadados originais. A extensão pode avaliar modelo e conteúdo durante o hook. Mudanças de payload não removem participantes. Destino, método e caminho ficam fixos na primeira versão.
- A aplicação concede permissões explicitamente. A declaração da extensão informa requisitos, sem poder ampliá-los. Leitura e escrita são independentes. Hooks não declarados não recebem dados.
- Preservar a porta padrão 7878. Propor porta 0 para o sistema escolher uma porta disponível, publicando o endereço efetivo só quando a instância estiver pronta. Hoje a CLI rejeita 0. O listener de inferência continua restrito a loopback.

### Callback na aplicação

Exemplo conceitual de SDK. O callback consulta o estado da aplicação. Só o SDK precisa conhecer o transporte entre processos.

```typescript
const gateway = await Parallax.start({
  port: 0,
  extensions: [{
    id: "workspace-access",
    required: true,
    match: { routes: ["openai"], paths: ["/v1/responses"] },
    permissions: ["request.body.read", "respond"],
    failurePolicy: "closed",
    timeoutMs: 300,
    async beforeSend(ctx) {
      const model = ctx.request.json().model
      if (await workspace.allows(model, ctx.signal)) return ctx.continue()
      return ctx.respond({
        status: 403,
        headers: { "content-type": "application/json" },
        body: { error: { message: "Modelo indisponível neste workspace." } }
      })
    }
  }]
})

try {
  await runHarness(gateway.address)
} finally {
  await gateway.stop()
}
```

O SDK infere os hooks pelos callbacks registrados. A aplicação pode agrupar vários callbacks em uma única conexão persistente. Uma extensão independente pode usar o mesmo SDK de extensões e implementar apenas uma transformação.

```python
@extension.on_request_body
def choose_model(ctx):
    return ctx.patch([
        {"op": "replace", "path": "/model", "value": ctx.config["model"]}
    ])
```

A configuração específica de cada extensão é privada dela. O exemplo pressupõe um modelo configurado e um corpo JSON com o campo `model`. Um patch inválido segue a política de falha.

## 4. Ciclo de vida e ordem

Construir uma lista por requisição em ordem crescente de prioridade, com desempate pela ordem de registro. Prioridade omitida vale zero. Executar uma etapa inteira antes da seguinte. Na ida, A → B → C. Na volta, C → B → A. Cada callback recebe o resultado já aplicado do anterior. Não executar mutações concorrentes sobre a mesma unidade de dados.

| Hook | Momento e dados | Efeito permitido |
| --- | --- | --- |
| `onRequest` | Rota resolvida, antes de ler o corpo | Observar, editar headers permitidos, responder |
| `onRequestBody` | Corpo completo dentro do limite | Substituir, aplicar patch, responder |
| `beforeSend` | Última fronteira antes de chamar o provedor | Inspecionar o resultado final autorizado, liberar ou responder |
| `onResponse` | Status e headers recebidos, antes de enviá-los ao harness | Editar status e headers permitidos, responder |
| `onResponseBody` | Resposta HTTP convencional completa, ainda retida | Substituir, aplicar patch, responder |
| `onEvent` | Evento SSE completo | Observar, substituir, aplicar patch JSON, descartar, emitir ou abortar |
| `onClientMessage` | Mensagem WebSocket completa do harness | Mesmas operações de evento na ida |
| `onProviderMessage` | Mensagem WebSocket completa do provedor | Mesmas operações de evento na volta |
| `onError` | Falha de transporte, execução ou protocolo | Observar e, quando permitido, fornecer resposta de recuperação |
| `onComplete` | Fim normal, inclusive resposta sintética ou HTTP 4xx/5xx completo | Observar resultado, uso disponível e tempos |
| `onClose` | Encerramento normal, cancelamento ou falha terminal | Limpar estado e observar o motivo |

`beforeSend` é uma etapa de validação final somente para leitura. Assim uma regra posterior não altera um payload que outra regra já autorizou. Uma política que precisa ver o último conteúdo de volta deve ocupar a última posição de execução na volta.

### Contexto e isolamento

- Usar um ID opaco gerado pelo gateway por requisição. Para WebSocket, incluir ID de conexão, direção e sequência por mensagem. Não interpretar uma conexão como um único turno de modelo.
- Expor rota, protocolo, etapa, prazos, direção, origem da resposta, dados permitidos e sinal de cancelamento. Preservar separadamente os metadados originais usados para seleção.
- Cada extensão possui estado privado por requisição, acessível na ida e na volta. Por exemplo, pode guardar um mapa temporário de marcadores e restaurá-los na resposta. Não enviar esse mapa a outras extensões.
- Estado entre requisições pertence à aplicação ou à extensão. Comunicação entre extensões exige metadados explicitamente autorizados, com namespace e tamanho limitado.
- Limpar o estado no encerramento mesmo se um processo falhar. O gateway agenda `onClose` uma única vez para cada participante ativo. A entrega a um processo morto é impossível e não deve impedir a limpeza local.

### Respostas antecipadas

O primeiro resultado terminal encerra a etapa. Um bloqueio na ida não contata o provedor. Se a resposta já estiver em andamento no upstream, cancelar a leitura e encerrar o corpo. Uma resposta sintética carrega origem, status final, headers e bytes no formato esperado pelo harness.

No desenho inicial, `respond` é terminal e pula os demais hooks de transformação, inclusive os da volta. Executar os observadores de conclusão e fechamento. Isso impede recursão e reescrita acidental de bloqueios, mas também permite que um cache pule verificações posteriores. Só conceder `respond` a extensões confiáveis. Para políticas obrigatórias, separar a capacidade de negar com 4xx/5xx da de responder com sucesso e ordenar as verificações antes de qualquer cache. Rejeitar na configuração combinações que permitam contornar uma política obrigatória.

## 5. Contrato de resultados

Cada chamada síncrona devolve um único resultado. O gateway valida permissões, operação, etapa, tamanho e consistência antes de aplicar qualquer mudança. Uma mutação rejeitada não deixa alterações parciais.

| Resultado | Semântica |
| --- | --- |
| `continue` | Preservar os dados atuais, sem serializar novamente |
| `replace` | Substituir a unidade atual autorizada, como corpo, conjunto editável de headers ou mensagem |
| `patch` | Aplicar [JSON Patch, RFC 6902](https://www.rfc-editor.org/rfc/rfc6902) ao documento JSON atual, de forma atômica |
| `respond` | Produzir uma resposta HTTP final antes do envio dos headers finais |
| `drop` | Remover apenas o evento ou a mensagem atual |
| `emit` | Substituir a unidade por uma sequência ordenada, incluindo o original explicitamente se desejado |
| `abort` | Cancelar o upstream e terminar o fluxo ativo com motivo seguro |

Os itens emitidos percorrem apenas os participantes restantes da etapa. Limitar quantidade e bytes acumulados por unidade original para impedir expansão ilimitada. Não permitir que uma extensão processe recursivamente os próprios itens.

Em HTTP, preservar headers repetidos e bytes originais quando não houver edição. Proteger Host, autenticação, framing e headers de conexão. Após alteração, recalcular ou remover comprimentos, validadores e digests afetados. Respeitar respostas sem corpo, como HEAD, 204 e 304. Rejeitar status ou headers inválidos e combinações incompatíveis com o transporte.

O autor define o erro entregue ao cliente. Por exemplo, uma regra pode devolver 429 com `Retry-After` e um corpo JSON compatível com o provedor. O gateway não deve presumir que o mesmo envelope serve para todas as APIs. O SDK deve distinguir texto, JSON e bytes. Um erro do provedor, como HTTP 429, segue a cadeia normal de resposta.

### Precedência de políticas obrigatórias

A aplicação marca verificações de acesso obrigatórias com `required: true`. Elas precisam de `failurePolicy: "closed"` e só podem observar, continuar ou negar. O plano ordena verificações obrigatórias de `beforeSend` antes dos demais callbacks dessa etapa. Se existirem, só permitir respostas sintéticas de sucesso na mesma etapa após a conclusão de todas elas. Uma regra de acesso que precisa do corpo final deve usar essa etapa. Uma resposta de sucesso antecipada em `onRequest` ou `onRequestBody` fica proibida nesse plano.

A permissão `respond` permite erros 4xx/5xx. Exigir também `respond.success` para sucesso 2xx, inclusive ao recuperar falhas ou converter um erro upstream em sucesso. Redirecionamentos sintéticos ficam fora da primeira versão. Se uma política obrigatória de saída exigir inspeção da resposta, proibir sucesso sintético que a contorne até que exista uma cadeia segura para essa resposta. Checar o plano na inicialização e o resultado efetivo em execução. Uma negativa explícita nunca é convertida em sucesso por `onError` ou pela política de falha aberta.

## 6. HTTP, streaming e mensagens

### Caminho direto e retenção

Sem hook interessado no corpo, encaminhar bytes progressivamente. Um hook só de headers não deve obrigar a carregar o corpo. Se uma regra exigir o corpo completo, reter apenas aquela direção, com limite aplicado mesmo sem Content-Length. Ler no máximo o necessário para detectar excesso. Nunca repassar um prefixo antes da decisão de uma política obrigatória.

Se o corpo estiver codificado, preservar os bytes no caminho direto. Para transformações, negociar uma codificação suportada ou recusar o processamento conforme a política de falha. Limitar também o tamanho após descompressão. Em falha aberta, só continuar se ainda for possível reproduzir integralmente os bytes originais daquela etapa. Não gerar uma mistura de prefixo transformado e restante original.

### SSE

1. Reconhecer `text/event-stream` com parâmetros. Separar eventos pelo enquadramento SSE, inclusive linhas CRLF, campos repetidos, comentários, identificadores e múltiplas linhas de dados. Um bloco de leitura TCP não define um evento.
2. Entregar ao hook um evento completo com acesso à representação original e aos campos. Filtrar por tipo quando possível. Preservar comentários de keepalive, marcadores de fim e eventos desconhecidos sem alteração quando o hook não os tratar.
3. Aplicar a cadeia em ordem, escrever e liberar cada evento pronto sem aguardar o fim da resposta. Se o cliente ficar lento, limitar a fila e desacelerar a leitura do upstream. Propagar cancelamentos imediatamente.
4. Um hook de corpo convencional não consome um stream infinito. Um filtro que depende de vários eventos precisa de estado e retenção limitada. Por exemplo, uma credencial pode vir dividida entre dois eventos. O gateway não promete recuperar bytes já entregues.

Antes do envio dos headers finais é possível escolher o status HTTP. Após esse ponto, rejeitar `respond`. Se houver um adaptador capaz de gerar um evento de erro válido, emitir esse erro e encerrar. Em modo bruto, cancelar o fluxo sem inventar um envelope. Não sinalizar conclusão bem-sucedida após truncamento.

### WebSocket

Antes do upgrade, aplicar as verificações HTTP compatíveis e permitir recusa HTTP. Depois do 101, tratar mensagens completas de texto e binárias separadamente em cada direção. Reagrupar fragmentos com limite, manter a ordem em cada direção e permitir progresso simultâneo na direção oposta. Serializar escritas por destino. Propagar fechamento e manter frames de controle fora da cadeia de negócio.

Preservar subprotocolos. Negociar compressão apenas quando o adaptador puder processá-la com limites. Uma extensão que exige inspeção de mensagens impede o uso de túnel opaco nessa rota. Se a capacidade estiver ausente e a regra for obrigatória, rejeitar o upgrade antes do 101. Após o upgrade, encerrar com código e motivo seguros ou usar mensagem de erro específica do protocolo quando suportada.

Uma política de conteúdo HTTP não cobre automaticamente mensagens WebSocket. O plano precisa declarar os transportes cobertos. Uma rota protegida deve recusar transportes que permitam contornar suas regras, inclusive durante as entregas intermediárias.

### Formatos dos provedores

O modo bruto conserva campos desconhecidos, objetos de ferramentas, conteúdo multimodal e extensões específicas. Adaptadores semânticos futuros podem oferecer modelo, mensagens, chamadas de ferramentas, deltas e uso quando reconhecidos. Campos ausentes ficam indisponíveis. Nunca estimar consumo como se fosse dado confirmado. Ao editar, preservar tudo que o adaptador não controla. Não traduzir silenciosamente protocolos ou eventos.

## 7. Execução multilíngue e ciclo de vida dos processos

Proposta preferencial para processos externos: gRPC bidirecional com contrato Protobuf versionado. Antes de criar um serviço próprio, validar o [External Processing do Envoy](https://www.envoyproxy.io/docs/envoy/latest/api-v3/service/ext_proc/v3/external_processor.proto) e seus [modos de processamento](https://www.envoyproxy.io/docs/envoy/latest/api-v3/extensions/filters/http/ext_proc/v3/processing_mode.proto) contra os casos de aceitação. O objetivo é reutilizar o que cobre HTTP sem incorporar uma dependência operacional do Envoy. Não presumir que blocos HTTP equivalem a eventos SSE ou mensagens WebSocket.

Essa decisão depende de uma prova de conceito. Comparar custo por evento, cancelamento, fluxo bidirecional, backpressure, resposta antecipada, interoperabilidade TypeScript/Python e facilidade de distribuir os SDKs. Se for preciso complementar o contrato, documentar as lacunas e manter só uma representação interna dos resultados.

### Inicialização

1. A aplicação carrega configuração de fonte confiável. Resolver executáveis e diretórios de trabalho explicitamente. Iniciar comandos por lista de argumentos sem shell implícito e com ambiente mínimo.
2. Estabelecer um canal de controle privado, separado da porta HTTP dos harnesses. Preferir socket local com permissões do usuário. Usar loopback autenticado com credencial efêmera por instância quando necessário. Não publicar segredos em argumentos, logs ou exemplos.
3. Iniciar cada processo uma vez ou conectar o SDK da aplicação. Negociar versão, identidade, hooks, permissões efetivas, limites e protocolos. Rejeitar incompatibilidades de versão principal. Recursos opcionais exigem negociação explícita.
4. Aguardar prontidão dentro de um prazo. Uma extensão indisponível com falha fechada impede a inicialização. Com falha aberta, anunciar estado degradado. Nunca anunciar uma política obrigatória como ativa se não puder executá-la.
5. Expor ao SDK o endereço de inferência, estado e método de encerramento. Não oferecer registro de extensões por uma requisição de inferência.

### Durante a execução

Reutilizar conexões e multiplexar requisições concorrentes com isolamento de estado. Correlacionar cada chamada por instância, requisição, etapa, direção e sequência quando aplicável. Propagar prazo restante e cancelamento. Ignorar resultados duplicados, tardios ou de outra geração do processo. Não repetir automaticamente uma chamada que possa ter efeitos externos.

No processo hospedeiro, o SDK despacha callbacks registrados pela aplicação. Um callback pode consultar dados da sessão ou serviços existentes. Ele recebe apenas dados autorizados e devolve operações, sem acesso direto ao socket do harness.

Em queda de processo, encerrar chamadas pendentes conforme a política, limitar reinícios com espera progressiva e evitar ciclos de reinicialização. Não retomar estado perdido no meio da requisição. Em shutdown, parar novas admissões, aguardar operações em curso até o prazo, encerrar também conexões com upgrade, cancelar pendências e finalizar somente processos pertencentes ao gateway. Uma aplicação que perde o canal de controle deve poder detectar a falha e parar os harnesses dependentes.

## 8. Falhas, recursos e privacidade

| Situação | Antes dos headers finais | Após início da resposta |
| --- | --- | --- |
| Regra devolve erro | Entregar status, headers e corpo escolhidos | Apenas abortar ou emitir erro compatível |
| Extensão falha em modo aberto | Continuar com última versão válida se íntegra | Continuar só quando a unidade atual puder ser preservada |
| Extensão falha em modo fechado | Erro local seguro, sem liberar a operação proibida | Cancelar upstream e encerrar o fluxo |
| Provedor indisponível | Preservar 502 atual, salvo recuperação explícita permitida | Encerrar sem repetir a chamada |
| Harness desconecta | Cancelar a operação e liberar recursos | Cancelar upstream, filas e callbacks |
| Observador de conclusão falha | Registrar falha operacional | Não alterar resultado entregue |

- Adotar falha fechada por padrão para hooks com poder de modificar ou bloquear. Exigir opção explícita de falha aberta. Falha aberta não desfaz transformações anteriores. Uma extensão com estado perdido não deve voltar a participar daquela operação.
- Diferenciar falha de execução de negativa deliberada. Para falhas locais, propor 503 para indisponibilidade ou saturação, 504 para prazo esgotado, 413 para requisição excessiva e 502 para resposta upstream impossível de processar. Um resultado ilegal não é uma negativa válida.
- `onError` recebe uma descrição sanitizada, sem invocar recursivamente o participante que falhou. Recuperação só antes dos headers e sem violar políticas obrigatórias. Se o próprio tratamento falhar, usar o erro seguro padrão. `onComplete` e `onClose` têm prazos próprios e não podem modificar a resposta.
- Limitar bytes por corpo, evento e mensagem, expansão por transformação, número de chamadas simultâneas, fila, tempo por hook e orçamento acumulado das extensões. Separar o prazo de execução de um hook do tempo total de geração do modelo. Não fixar um timeout curto para toda a geração.
- Ocultar por padrão Authorization, cookies, chaves em headers, parâmetros sensíveis e credenciais em URLs. Conceder acesso a campos sensíveis específicos apenas quando indispensável. Nunca entregar automaticamente o ambiente do processo pai. Não registrar corpos, prompts, credenciais ou saída arbitrária de extensões.
- Expor métricas de duração por etapa, tempo até o primeiro evento, bytes, saturação, falhas, bloqueios e cancelamentos. Evitar labels com conteúdo livre ou IDs individuais. Usar correlação opaca em diagnósticos locais.
- Processos separados isolam falhas. Um programa executado com os privilégios do usuário ainda pode acessar arquivos e rede. Tratar extensões externas como código confiável até existir confinamento real. Avaliar sandbox ou WebAssembly com capacidades restritas em uma etapa futura.

## 9. Plano de entrega

| Etapa | Entrega | Critério para avançar |
| --- | --- | --- |
| 1 | Pipeline Go testável, contexto, HTTP e respostas locais | Testes determinísticos com extensões em memória e regressão do caminho direto |
| 2 | Prova de transporte externo, supervisão, contrato versionado e SDK TypeScript | Mesma regra em processo separado e callback da aplicação, sem recompilar o gateway |
| 3 | SSE e WebSocket | Transformação incremental com limites, cancelamento e recusa de bypass |
| 4 | SDK Python e adaptadores semânticos sob demanda | Mesmos casos de conformidade em duas linguagens, preservando campos nativos |
| 5 | Distribuição, sandbox ou WebAssembly se houver demanda | Modelo de confiança documentado e custo medido |

Manter o gateway utilizável a cada etapa. Só anunciar uma capacidade como suportada após validar seu comportamento com transporte real e um provedor simulado. Não tratar configuração de política incompatível como sucesso silencioso.

## 10. Testes de aceitação

| Caso | Evidência esperada |
| --- | --- |
| Sem extensões | Suite atual passa. Caminhos escapados, query repetida, headers, corpos binários, SSE e upgrade preservados |
| Composição | A e B alteram um JSON em sequência. O provedor recebe o resultado combinado. Na volta, B executa antes de A |
| Escopo | Duas rotas e métodos distintos acionam apenas os participantes correspondentes, sem confiar na identidade alegada pelo cliente |
| Bloqueio | 403 com corpo definido pela aplicação chega ao harness. Contador de chamadas do provedor permanece zero |
| Cache | Hit devolve 200 sem upstream. Com verificação obrigatória negada, o cache nunca fornece o conteúdo |
| Mutação e recuperação | Patch inválido não aplica operações parciais. Falha aberta preserva a última versão válida. Falha fechada impede envio |
| Resposta HTTP | Transformar corpo, status e headers sem comprimento obsoleto. Preservar erro 429 e headers repetidos quando não alterados |
| SSE | Partir um evento em várias leituras, juntar eventos numa leitura, testar CRLF e dados multilinha. Primeiro evento chega antes do fim do upstream |
| Emissão e descarte | Itens emitidos mantêm ordem, não retornam ao emissor e respeitam limites. Descartar um evento não encerra os demais |
| Erro tardio | Após primeiro byte, nenhum segundo status HTTP. Cancelamento e erro de protocolo ou fechamento observáveis |
| WebSocket | Mensagens fragmentadas, texto e binário em ambas as direções. Ping, pong, fechamento e recusa antes de upgrade funcionam |
| Concorrência | Requisições simultâneas não compartilham estado. Resultados atrasados não afetam outra requisição. Testes com detector de corrida |
| Supervisão | Queda, incompatibilidade, timeout, fila cheia, cancelamento e shutdown não deixam processos órfãos nem chamadas presas |
| Privacidade | Extensão sem permissão e logs não recebem segredos de teste, inclusive em query. Tentativas de trocar destino falham |
| Interoperabilidade | Extensões externas e callbacks passam pelas mesmas entradas e produzem resultados equivalentes |
| Regressão dos clientes | Executar Codex, Claude Code, OpenCode, Grok Build e Antigravity com credenciais fictícias e upstream local. Distinguir testes pulados de testes aprovados |

Antes de escolher limites padrão, medir latência p50/p95/p99, tempo até o primeiro evento, throughput, alocações e memória sob concorrência. Comparar a base sem extensões, pipeline vazio, observador de headers, transformação JSON e processamento por evento. Incluir cliente lento, corpo grande e falha do processo externo. Registrar hardware, carga e resultados antes de estabelecer orçamentos de regressão.

## 11. Questões para fechar antes de estabilizar o contrato

1. Qual parte do contrato do Envoy pode ser reutilizada diretamente e qual operação precisa de suporte próprio para eventos ou mensagens?
2. Qual mecanismo de controle local oferece a melhor experiência em macOS, Linux e Windows para os SDKs?
3. Quais limites e políticas de recuperação são adequados após medir workloads reais?
4. Quais provedores justificam os primeiros adaptadores semânticos e envelopes de erro?
5. Há demanda por extensões não confiáveis, recarga sem reinício ou registro dinâmico? Até lá, manter processos locais confiáveis e configuração estática.

A próxima atividade proposta é validar a ordem, os resultados e o bloqueio com testes de contrato em memória. A escolha do transporte externo deve continuar substituível até a prova de interoperabilidade.
