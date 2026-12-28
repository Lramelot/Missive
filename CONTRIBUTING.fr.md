# Contribuer à Pinson

[English](CONTRIBUTING.md)

Bugs, idées, traductions et code sont les bienvenus, en français ou en anglais.

Pour un bug ou une idée, [ouvrez un formulaire](https://github.com/Lramelot/Pinson/issues/new/choose). Pour du code,
une petite correction peut arriver directement en pull request. Pour un changement plus gros, parlons-en d'abord dans
une issue, pour ne pas y passer un week-end si l'idée ne convient pas.

Les issues et les pull requests sont publiques. N'y mettez ni message privé, ni nom, ni cookie, ni code PIN.

## Préparer son poste

Il faut :

- [Rust](https://rustup.rs), version stable ;
- [Go](https://go.dev/dl/) 1.27 ou plus récent ;
- sous Windows, les [Visual Studio Build Tools](https://visualstudio.microsoft.com/visual-cpp-build-tools/) avec
  « Développement Desktop en C++ » ;
- sous macOS, Xcode.

Pinson est développé sous Windows. La version Mac passe les mêmes tests, mais elle est beaucoup moins utilisée. Linux
n'est pas pris en charge.

Compilez ensuite le processus Go, puis lancez l'app en mode démo. Ces commandes marchent dans PowerShell comme dans
bash :

```
git clone https://github.com/Lramelot/Pinson.git
cd Pinson
go -C bridge build -o missive-bridge.exe .
cargo run -- --demo
```

Sous macOS, le premier fichier s'appelle `missive-bridge`, sans `.exe`. La première compilation Rust est longue : elle
passe par plusieurs centaines de bibliothèques. Ensuite, seule l'app est recompilée.

## Mode démo ou votre propre compte

`--demo` fonctionne avec des discussions inventées, et avec sa propre session, ses réglages, ses brouillons et son cache.
Pas besoin de compte Messenger. Presque tout peut se développer ainsi.

En mode démo, ne touchez pas à deux choses, car elles agissent au-dehors :

- « Lancer au démarrage » modifie la même entrée Windows qu'un Pinson installé, et lancerait votre version sans
  `--demo`.
- Se déconnecter efface les données de navigation de la page de connexion de l'app installée, et le bouton de connexion
  ouvre ensuite le vrai messenger.com.

Fermer la fenêtre laisse l'app dans la zone de notification. Quittez-la depuis son icône avant de la relancer. Sinon,
`cargo run` ne fait que rouvrir l'ancienne fenêtre, avec l'ancien code.

> [!CAUTION]
> Sans `--demo`, une version de développement utilise la même session, les mêmes réglages et le même cache de
> messages qu'un Pinson installé. Quittez d'abord l'app installée depuis son icône : tant qu'elle tourne, votre version
> se ferme aussitôt et c'est la fenêtre installée qui s'affiche. Gardez aussi en tête que Meta peut suspendre un compte
> utilisé avec un client non officiel.

## Lancer les tests

Voici les vérifications faites à chaque envoi :

```
cargo clippy --package missive --all-targets -- -D warnings
cargo test --package missive
go -C bridge vet ./...
go -C bridge test ./...
```

Les tests n'ont besoin ni de compte ni de réseau. Pour n'en lancer qu'une partie :

```
cargo test --package missive planner
go -C bridge test -run TestDispatcher ./...
```

GitHub lance aussi les tests Go avec `-race`, sous Linux. Pour le faire sous Windows, il faut GCC (MinGW-w64) dans le
PATH : Go ne sait pas utiliser le compilateur de Visual Studio.

## S'y retrouver dans le code

[docs/architecture.md](docs/architecture.md) (en anglais) explique comment les deux processus travaillent ensemble, à
quoi sert chaque fichier, et comment ajouter un réglage, un texte ou une commande. Les messages qu'ils s'échangent sont
décrits dans [docs/bridge-protocol.md](docs/bridge-protocol.md), en anglais aussi.

## Proposer un changement

- Un seul sujet par pull request. Regardez d'abord comment le code voisin règle le même problème.
- Ajoutez un test quand vous corrigez un bug ou changez un comportement. Vérifiez qu'il échoue sans votre changement.
- Chaque texte de l'app existe en français et en anglais, dans `app/locales/`. Un test échoue s'il en manque un. Si vous
  ne parlez qu'une des deux langues, dites-le dans la pull request.
- Ne lancez pas `cargo fmt` sur tout le projet : le code Rust n'est pas formaté avec, et votre changement s'y noierait.
  Le code Go, lui, suit `gofmt`.
- Si le changement se voit à l'usage, ajoutez une ligne sous « Non publié » dans `CHANGELOG.fr.md` et `CHANGELOG.md`.
- Pour un changement visuel, joignez une capture prise en mode démo.
- Les messages de commit peuvent être en français ou en anglais.

### Les noms qui doivent rester « missive »

L'app s'appelait Missive jusqu'à la version 0.3.5. Les exécutables, les dossiers de données, l'identifiant Windows
`Missive.Desktop`, les variables `MISSIVE_*` et les constantes du chiffrement portent encore ce nom. Les renommer
déconnecterait les gens ou leur ferait perdre des données : laissez-les tels quels.

## Travailler avec un agent IA

C'est possible. [AGENTS.md](AGENTS.md) lui donne les commandes, l'organisation du code et les règles du projet. Beaucoup
d'agents lisent ce fichier d'eux-mêmes, et `CLAUDE.md` y renvoie Claude Code.

Vous répondez de ce que vous envoyez : relisez le changement, lancez les tests, essayez-le en mode démo et soyez prêt à
en discuter. Ne donnez jamais à un agent vos cookies Messenger, votre code PIN ou votre dossier `%APPDATA%\Missive`.

## Failles de sécurité

Si vous trouvez un moyen de lire les messages, la session ou les clés de quelqu'un, ne le décrivez pas dans une issue
publique. Ouvrez-en une qui dit seulement que vous voulez signaler un problème de sécurité, et nous trouverons un moyen
d'en parler en privé.

## Licence

Pinson est sous licence [AGPL-3.0-or-later](LICENSE). En envoyant une contribution, vous acceptez de la publier sous
cette licence.
