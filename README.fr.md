<div align="center">

<img src="site/logo.svg" width="88" alt="">

# Pinson

Facebook Messenger dans une vraie app Windows. Libre, gratuite et non officielle.

[**Télécharger pour Windows**](https://github.com/Lramelot/Pinson/releases/latest/download/Pinson-win-Setup.exe) · [Site](https://lramelot.github.io/Pinson/) · [Nouveautés](CHANGELOG.fr.md) · [English](README.md)

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/sombre.png">
  <img src="docs/images/clair.png" width="860" alt="La fenêtre de Pinson : la liste des discussions à gauche, une discussion de groupe à droite">
</picture>

<sub>Mode démo : les personnes et les messages sont inventés.</sub>

</div>

Pinson affiche vos discussions Messenger, chiffrées comprises, dans leur propre fenêtre. L'interface
est écrite en Rust avec [GPUI](https://www.gpui.rs), la boîte à outils de l'éditeur Zed. Un petit
programme en Go, basé sur [mautrix-meta](https://github.com/mautrix/meta), se charge de parler à Meta.

Meta a [arrêté ses propres apps Messenger](https://techcrunch.com/2025/12/15/facebook-messengers-desktop-app-is-no-more/)
pour Windows et Mac en décembre 2025.

> [!WARNING]
> Pinson n'est ni fait ni approuvé par Meta. Utiliser un client non officiel est contraire aux
> conditions de Messenger : Meta peut vous demander de vérifier votre compte, ou le suspendre. Si
> perdre ce compte vous poserait problème, ne l'utilisez pas avec Pinson.

## Ce que Pinson ajoute à Messenger

<img align="right" width="270" src="docs/images/recherche.png" alt="Résultats de la recherche de:Lucas, regroupés par discussion">

- Programmer un message pour ce soir, ou pour une date dans l'année (Pinson doit alors être ouvert).
- Chercher avec `de:Lucas`, `dans:Coloc`, `a:photo` ou `avant:mars 2025`.
- Lire un message sans envoyer le « vu », et écrire sans afficher « écrit… ».
- Définir des heures calmes, et laisser quand même passer certaines personnes ou certains mots.
- Se faire rappeler un message, ou le garder dans des favoris privés.
- Ranger les discussions dans vos propres dossiers, et enregistrer des réponses à rappeler avec `/`.
- Exporter une discussion en HTML, Markdown ou JSON, avec toutes ses photos et ses fichiers.
- Écrire hors connexion : les messages partent au retour du réseau.

<br clear="all"><br>

<img src="docs/images/programmer.png" width="860" alt="Le menu d'envoi programmé : ce soir, demain, lundi, ou choisir une date">

Pour le reste, vous serez en terrain connu : groupes, réponses, réactions, mentions, modifications,
sondages, messages épinglés, messages vocaux, photos, vidéos et fichiers. Les notifications Windows
permettent de répondre sans ouvrir l'app, et il y a un thème sombre. L'interface existe en français
et en anglais.

Pinson ne gère pas les appels audio et vidéo. Pour appeler, il faut encore passer par Messenger.

## Installer

Téléchargez [`Pinson-win-Setup.exe`](https://github.com/Lramelot/Pinson/releases/latest/download/Pinson-win-Setup.exe)
et lancez-le. Il s'installe pour votre compte Windows seulement, sans droits administrateur, puis se
met à jour tout seul.

L'installeur n'est pas encore signé : Windows peut afficher « Windows a protégé votre ordinateur ».
Choisissez « Informations complémentaires », puis « Exécuter quand même ». GitHub compile chaque
version publiquement à partir de ce dépôt. Vous pouvez
[lire comment](.github/workflows/release.yml), ou le compiler vous-même.

Au premier lancement, vous vous connectez sur la page de Messenger, dans une fenêtre intégrée. Si vous
avez des discussions chiffrées, Pinson demande ensuite votre code PIN Messenger pour restaurer leur
historique. Activez avant la double authentification sur votre compte : mautrix-meta le recommande.

Il existe aussi un paquet Mac expérimental. Il n'est pas signé, donc macOS le bloque par défaut, et il
est beaucoup moins testé que la version Windows.

## Confidentialité

Pinson n'a ni serveur ni télémétrie. L'app parle à Meta pour vos messages et à GitHub pour ses mises à
jour.

Pinson ne voit jamais votre mot de passe. Il garde les cookies de session, que Windows chiffre sur votre
disque (DPAPI) avec le cache des messages. Les clés du chiffrement de bout en bout et les photos et
fichiers téléchargés, eux, ne sont pas chiffrés par Pinson : seul votre compte Windows les protège.

L'app s'appelait Missive, et ses dossiers portent encore ce nom :

| Dossier | Contenu |
|---|---|
| `%APPDATA%\Missive` | session, réglages, cache des messages, clés de chiffrement |
| `%LOCALAPPDATA%\Missive\cache` | médias téléchargés, miniatures, photos de profil |
| `%LOCALAPPDATA%\Missive\logs` | journaux techniques, sans texte de message, ni noms, ni cookies |

## Bugs et idées

Dans l'app, ouvrez les Paramètres et choisissez « Signaler un problème » : le diagnostic est copié et un
formulaire s'ouvre ici, sur GitHub. Vous pouvez aussi
[ouvrir le formulaire directement](https://github.com/Lramelot/Pinson/issues/new/choose). Tout y est
public, donc n'y mettez ni message privé ni nom.

## Compiler soi-même

Il faut Rust stable (avec MSVC sous Windows, ou Xcode sous macOS) et Go 1.27 ou plus récent.

```
go -C bridge build -o missive-bridge.exe .
cargo run -- --demo
```

Sous macOS, le premier fichier s'appelle `missive-bridge`, sans `.exe`. `--demo` lance l'app avec des discussions
inventées, pratique pour l'essayer sans compte.
Pour une vraie compilation : `cargo build --release`. L'app cherche `missive-bridge(.exe)` à côté de son
exécutable, puis dans `bridge/`, ou là où pointe la variable `MISSIVE_BRIDGE`.

| Dossier | Contenu |
|---|---|
| `app/` | l'interface, en Rust |
| `bridge/` | le processus Go qui parle à Meta, avec mautrix-meta et whatsmeow |
| `docs/bridge-protocol.md` | le protocole JSON entre les deux, sur stdin et stdout (en anglais) |
| `packaging/` | l'installeur Windows et le paquet macOS ([notes](packaging/README.md)) |

## Contribuer

Bugs, idées, traductions et code sont les bienvenus. [CONTRIBUTING.fr.md](CONTRIBUTING.fr.md) explique comment préparer
son poste, lancer les tests et proposer un changement, et [docs/architecture.md](docs/architecture.md) comment le code est
organisé (en anglais). Si vous travaillez avec un agent IA, [AGENTS.md](AGENTS.md) est pour lui.

## Licence

[AGPL-3.0-or-later](LICENSE), comme mautrix-meta. La police Figtree est sous
[SIL Open Font License](app/assets/fonts/Figtree-OFL.txt). Messenger et Facebook sont des marques de Meta.
