// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import type { DocArticle } from "../types"

export const conexoesArticle: DocArticle = {
  slug: "conexoes-event-gateway",
  title: "Gerenciamento de Conexões",
  description:
    "Cadastre e gerencie conexões com clusters Kafka e servidores NATS no dashboard.",
  icon: "Cable",
  tags: ["kafka", "nats", "conexões", "clusters", "jetstream", "gerenciamento"],
  content: [
    {
      id: "criar-conexao",
      title: "Criando uma Conexão",
      body: `Para cadastrar uma nova conexão:

1. Acesse **Integrações > Event Gateway** no menu lateral
2. Clique em **Gerenciar Conexões**
3. Clique em **Criar Conexão**
4. Selecione o **Tipo de Conexão** (Apache Kafka ou NATS)
5. Preencha os campos específicos do provedor
6. Clique em **Salvar**

Ao salvar uma conexão em uso, todas as réplicas do Event Gateway aplicam a alteração, sem reinício. As sessões SSE e WebSocket abertas nela terminam; ao reconectar, os clientes usam os novos dados. Os webhooks recomeçam na conexão nova. Uma conexão que não abre, por exemplo com o broker fora do ar, é tentada de novo com intervalo crescente de até 30 segundos, e suas Event APIs voltam a atender quando ela abre. O navegador de tópicos do console abre uma conexão Kafka separada.

> **Nota:** O tipo de conexão não pode ser alterado após a criação. Para trocar de Kafka para NATS (ou vice-versa), crie uma nova conexão.`,
    },
    {
      id: "conexao-kafka",
      title: "Conexão Kafka",
      body: `**Campos para conexão Kafka:**

| Campo | Obrigatório | Descrição |
|-------|-------------|-----------|
| **Nome** | Sim | Nome identificador da conexão |
| **Descrição** | Não | Descrição do cluster |
| **Brokers** | Sim | Lista de brokers separados por vírgula (ex: \`kafka:9092, kafka2:9092\`) |
| **Protocolo de Segurança** | Sim | PLAINTEXT, SSL, SASL_PLAINTEXT, SASL_SSL |
| **Mecanismo SASL** | Condicional | PLAIN, SCRAM-SHA-256, SCRAM-SHA-512 (se SASL) |
| **Usuário/Senha SASL** | Condicional | Credenciais SASL (obrigatórias com SASL_PLAINTEXT e SASL_SSL) |
| **Certificado da CA** | Não | CA em PEM que verifica os brokers (com SSL e SASL_SSL). Vazio usa as CAs do sistema |
| **Certificado e chave do cliente** | Não | Par em PEM para TLS mútuo (com SSL e SASL_SSL). A chave nunca é exibida depois de salva |
| **Ativo** | Sim | Toggle para habilitar/desabilitar |

**Protocolos de Segurança:**

| Protocolo | Descrição | Quando Usar |
|-----------|-----------|-------------|
| **PLAINTEXT** | Sem criptografia nem autenticação | Desenvolvimento local |
| **SSL** | TLS com verificação do broker e certificado de cliente opcional (mTLS) | Conexões TLS sem SASL |
| **SASL_PLAINTEXT** | Autenticação SASL sem criptografia (com PLAIN, a senha passa em texto claro) | Apenas redes internas isoladas; prefira SASL_SSL |
| **SASL_SSL** | Autenticação SASL + criptografia TLS | **Produção**, clusters na nuvem (AWS MSK, Confluent Cloud) |

**Mecanismos SASL:**

- **PLAIN** — usuário/senha simples (mais comum com MSK, Confluent Cloud)
- **SCRAM-SHA-256** — challenge-response com hash SHA-256
- **SCRAM-SHA-512** — challenge-response com hash SHA-512 (mais seguro)

Com SSL e SASL_SSL, o Event Gateway e o console verificam o certificado dos brokers e exigem TLS 1.2 ou superior. Configurações que a conexão não usaria (certificados sem TLS, credenciais SASL sem um protocolo SASL) são recusadas ao salvar.

**Credenciais write-only.** A senha SASL, o token, a NKey seed, as credentials NATS e a chave TLS do cliente nunca são exibidos depois de salvos: o formulário mostra apenas que há um valor armazenado, e deixar o campo vazio mantém esse valor. Com \`GATEWAY_CONFIG_KEY\` definida, o backend os armazena selados e o Event Gateway os abre com a mesma chave.`,
    },
    {
      id: "conexao-nats",
      title: "Conexão NATS",
      body: `**Campos para conexão NATS:**

| Campo | Obrigatório | Descrição |
|-------|-------------|-----------|
| **Nome** | Sim | Nome identificador da conexão |
| **Descrição** | Não | Descrição do servidor |
| **URLs NATS** | Sim | Lista de URLs separadas por vírgula (ex: \`nats://server:4222\`) |
| **Autenticação** | Sim | Nenhuma, Token, NKey seed ou Credenciais (.creds): uma por conexão |
| **Token** | Com Token | Token de autenticação simples |
| **NKey Seed** | Com NKey seed | Seed NKey de usuário para autenticação Ed25519 (formato \`SUAA...\`) |
| **Credenciais** | Com Credenciais | Conteúdo do arquivo \`.creds\` (JWT do usuário + NKey seed) |
| **JetStream** | Não | Habilita persistência e consumers duráveis |
| **Configuração dos streams** | Não | Com JetStream: retenção (limites ou interesse), armazenamento (arquivo ou memória), réplicas (1 a 5) e idade máxima dos streams que o Event Gateway cria |
| **TLS** | Não | Conecta com TLS. URLs \`tls://\` também ativam TLS |
| **Certificado da CA** | Não | CA em PEM que verifica o servidor (com TLS). Vazio usa as CAs do sistema |
| **Certificado e chave do cliente** | Não | Par em PEM para TLS mútuo (com TLS). A chave nunca é exibida depois de salva |
| **Ativo** | Sim | Toggle para habilitar/desabilitar |

**NATS Core vs JetStream:**

| Feature | NATS Core | NATS JetStream |
|---------|-----------|----------------|
| **Persistência** | ❌ Efêmero | ✅ Persistente em disco |
| **Consumer Groups** | QueueSubscribe (balanceamento) | Durable Consumers (com offset). Sem \`group\`, a sessão SSE ou WebSocket tem um consumidor só dela, removido quando ela termina |
| **Replay** | ❌ Apenas mensagens futuras | ✅ Replay desde qualquer ponto |
| **Entrega (SSE, WebSocket, REST Consume)** | No máximo uma vez: só quem está conectado recebe | Pelo menos uma vez com um grupo nomeado: a confirmação vem depois da entrega, e o que não foi entregue volta ao grupo (às vezes fora de ordem) |
| **REST Consume** | Timeout-based (best effort) | Pull-based: confirma o que a resposta levou |
| **Webhook** | ✅ Funciona | ✅ Funciona |

> **Recomendação:** Habilite **JetStream** para Event APIs que usam REST Consume, Webhook ou qualquer cenário que exija persistência e replay de mensagens. Use NATS Core apenas para pub/sub efêmero e baixa latência.

**Métodos de autenticação NATS:**

1. **Token** — autenticação simples com string compartilhada
2. **NKey** — autenticação Ed25519 com par de chaves (mais seguro, sem compartilhar segredos)
3. **Credentials (.creds)** — arquivo que combina JWT do usuário + NKey (para NATS com Account Server)

Cada conexão usa um só método. Ao trocar de método e salvar, o valor guardado do método anterior é apagado. Se uma conexão antiga tiver vários métodos salvos, escolha qual manter antes de salvar. A opção **Nenhuma** apaga todos.

**Credenciais (.creds):** cole o arquivo inteiro, como o \`nsc\` gera, com o bloco do JWT e o da NKey seed. O backend confere que o JWT é do usuário da seed. O Event Gateway usa o conteúdo em memória, então não há arquivo para montar no container. Como os outros segredos da conexão, ele nunca é exibido depois de salvo e é guardado selado quando \`GATEWAY_CONFIG_KEY\` está definida. Conexões que guardavam um caminho de arquivo precisam do conteúdo colado de novo: até lá, o Event Gateway não conecta por elas, e o erro diz o que falta.

**Streams JetStream:**

- O Event Gateway usa o stream que já contém o subject, como ele está, qualquer que seja o nome: a configuração da conexão não altera streams existentes.
- Sem stream, ele cria um no primeiro produce ou na primeira leitura, com a configuração da conexão. Por padrão, \`orders.events\` gera \`ORDERS_EVENTS\`. Se o nome estiver ocupado, for longo demais ou contiver separadores de caminho, o gateway usa um nome derivado do hash do subject. A configuração padrão guarda mensagens por 7 dias em arquivo, em uma réplica.
- Com retenção por **interesse**, se nenhum consumidor corresponder ao subject no momento do envio, o JetStream confirma a publicação e descarta a mensagem. Para permitir que o primeiro grupo leia o histórico, escolha **limites**.
- Um subject com curingas (\`orders.*\`, \`orders.>\`) pode ser lido, mas não recebe produce, e o Event Gateway não cria stream para ele: crie um stream que o contenha.
- Um grupo novo com \`latest\` recebe só as mensagens produzidas depois da criação do grupo. Com \`earliest\`, recebe o histórico disponível que corresponde ao subject. Em um stream compartilhado, use prefixos de grupo distintos por subject. Para reutilizar um consumidor, ele precisa ter um único filtro igual ao subject da Event API.`,
    },
    {
      id: "kafka-vs-nats",
      title: "Kafka vs NATS — Comparativo",
      body: `**Quando usar Kafka:**

- Volume muito alto de dados (> 100k msgs/s)
- Event sourcing e log compactado
- Múltiplos consumidores independentes no mesmo tópico
- Retenção longa de dados (dias/semanas)
- Ecossistema maduro (Kafka Connect, ksqlDB, Schema Registry)
- Compliance (PCI-DSS, HIPAA) — auditoria completa com offsets

**Quando usar NATS Core:**

- Comunicação entre microserviços (request/reply, pub/sub)
- Latência ultra-baixa (< 1ms)
- Comandos e controle em tempo real
- Cenários onde perder mensagens é aceitável
- Deploy simples (binário único, zero dependências)

**Quando usar NATS JetStream:**

- IoT e telemetria (alto volume, persistência necessária)
- Filas de trabalho (work queues) com acknowledgment
- Cenários que precisam de replay mas sem a complexidade do Kafka
- Edge computing (NATS roda em dispositivos embarcados)
- Quando precisar de Kafka-like guarantees com operação mais simples`,
    },
  ],
}
