# Tor: como o fórum é publicado

O container `tor` só publica o onion service; o container `forum` não tem
rede nenhuma (`network_mode: none`). Os dois se falam por um socket Unix no
volume `forum-sock`, então nem um bug no app consegue revelar o IP do servidor.

```
Tor Browser ── 3 relays ── ponto de encontro ── 3 relays ── tor ──(socket Unix)── forum
```

## A configuração (`tor/torrc`)

| Linha | Para quê |
|---|---|
| `SocksPort 0` | Este Tor não navega; só publica o serviço. |
| `HiddenServiceDir /var/lib/tor/forum` | Guarda a chave privada do endereço `.onion` (volume `tor-data`: **faça backup**). |
| `HiddenServicePort 80 unix:/run/forum/forum.sock` | A porta 80 do `.onion` vai para o socket do fórum. |
| `HiddenServiceExportCircuitID haproxy` | Antes de cada conexão, o Tor manda uma linha `PROXY` com o ID do circuito. O fórum usa esse ID no lugar do IP (que não existe atrás do Tor) para limitar logins e cadastros por visitante. O fórum só lê essa linha no socket Unix. |
| `HiddenServiceNumIntroductionPoints 5` | Pontos de introdução são os relays onde o visitante chega primeiro. 5 em vez de 3 mantém o site alcançável quando alguns estão lentos ou atacados. Quase não muda a latência. |
| `MetricsPort 127.0.0.1:9035` | Números deste Tor, só dentro do container. O `deploy/update.sh` espera por eles para saber que o `.onion` está alcançável, e falha se isso não acontecer em 5 minutos. |
| `HiddenServiceEnableIntroDoSDefense 1` | Os pontos de introdução limitam a taxa de pedidos de introdução. |
| `HiddenServicePoWDefensesEnabled 1` | Prova de trabalho (abaixo). |
| `HiddenServiceMaxStreams 32` + `...CloseCircuit 1` | No máximo 32 conexões abertas por circuito; quem passar disso tem o circuito fechado. O fórum mantém conexões ociosas por 120 s (abrir outra custa um round trip pelo Tor), e isso impede um só circuito de ocupar muitas das 1024 vagas. O Tor Browser abre no máximo 6 por site. |

## Defesa por prova de trabalho (PoW)

Sob ataque (muitos pedidos de introdução), o serviço passa a exigir que cada
cliente resolva um pequeno quebra-cabeça antes de ser atendido, e atende
primeiro quem fez mais trabalho. Visitantes normais quase não percebem (o Tor
Browser resolve sozinho); um atacante precisa gastar CPU por conexão. Sem
ataque, nada muda.

Exige **Tor 0.4.8 ou mais novo**, nos dois lados (o Tor Browser 13 ou mais
novo já tem). A imagem usa o Tor do Alpine, reconstruída toda semana. Para
conferir a versão em uso:

```sh
sudo docker compose exec tor tor --version
```

Com uma versão antiga, a opção é ignorada com um aviso no log
(`sudo docker compose logs tor`).

## Latência: de onde vem

Medido com `scripts/bench_onion.sh` (cliente e serviço na mesma máquina,
mas pelo caminho normal de 3 + 3 saltos): cada ida e volta pelo circuito
custa ~0,85 s; uma conexão nova custa duas (abrir o stream e o pedido),
~1,7 s. O servidor responde em menos de 1 ms. Por isso o fórum economiza
round trips e bytes:

- **CSS dentro da página:** um arquivo separado custava +1 s na primeira
  visita, e o Tor Browser esquece o cache a cada nova identidade.
- **Conexões mantidas por 120 s:** quem lê uma página e clica de novo não
  paga outra vez a abertura do stream (~0,85 s).
- **"Voltar" sem rede:** as páginas ficam na memória do navegador
  (`Cache-Control: private, no-cache`), e um recarregamento de página que não
  mudou volta como `304` vazio (ETag).
- **gzip no HTML:** uma página de 50 posts cai de 50–80 KB para 3–4x menos.
  O token CSRF vai mascarado de outro jeito em cada resposta, então a
  compressão não o revela (ataque BREACH).

Para medir no seu servidor: `./scripts/bench_onion.sh http://SEU-ENDERECO.onion`
(precisa de `tor` rodando localmente e `curl`).

## Escalar no futuro: Onionbalance

O [Onionbalance](https://onionbalance.readthedocs.io/) publica um endereço
`.onion` único cujos pontos de introdução apontam para várias instâncias do
serviço, cada uma com seu próprio Tor; o tráfego se divide entre elas.

Hoje não é necessário: uma instância do fórum atende muito mais do que um
onion service consegue entregar, e o gargalo é a rede Tor, não o app. Também
não é trivial aqui: o fórum guarda tudo num arquivo SQLite local, então várias
instâncias precisariam de um banco compartilhado (ou de réplicas só de
leitura). Se um dia for preciso, o primeiro passo é rodar vários containers
`tor` (cada um com seu `HiddenServiceDir`) apontando para o mesmo socket do
mesmo fórum, com o Onionbalance na frente: isso divide a carga do Tor, que é a
parte cara, sem mexer no banco.

## Single Onion Service: o atalho que **não** está ativado

```
HiddenServiceNonAnonymousMode 1
HiddenServiceSingleHopMode 1
```

Com isso o servidor fala direto com o ponto de introdução e o de encontro, sem
os 3 relays do lado do serviço. O caminho fica com cerca de metade dos saltos,
e cada round trip fica bem mais rápido.

O custo: **o serviço deixa de ser anônimo.** Os relays com que ele fala
diretamente veem o IP do servidor, e qualquer um que opere relays pode
descobrir onde o fórum está hospedado. Faz sentido para quem já é público (um
jornal que também oferece um `.onion`), não para um fórum cujo ponto é não
revelar o servidor. A decisão é do dono do fórum; por padrão fica desligado e
este repositório não o ativa.
