# AI Research Plan — New Go Telegram Userbot
## Reference Study, Technical Investigation & Architecture Foundation

**Document Type:** AI Research & Engineering Instructions  
**Project Stage:** Pre-development / Research  
**Primary Language:** Go  
**Platform:** Telegram MTProto  
**Architecture Status:** Undecided — research required  
**Implementation Status:** Not authorized during research phase

---

# 1. Project Objective

Melakukan riset teknis dan komparatif untuk merancang userbot Telegram baru menggunakan Go.

Proyek ini tidak bertujuan sekadar mem-porting Ultroid, Userge, Pyrogram, atau Kurigram ke Go.

Tujuan utamanya adalah menghasilkan userbot yang:

- Memiliki pengalaman penggunaan dan kelengkapan fitur setara atau lebih baik daripada userbot Python populer.
- Memanfaatkan keunggulan Go dalam concurrency, memory management, deployment, dan maintainability.
- Memiliki runtime yang ringan dan predictable.
- Memiliki arsitektur modular tanpa abstraksi berlebihan.
- Memiliki sistem plugin yang mudah dikembangkan dan dipelihara.
- Memiliki integrasi Telegram MTProto yang andal.
- Memiliki lifecycle, error handling, reconnect, dan resource management yang jelas.
- Dapat dikembangkan secara bertahap tanpa harus merombak fondasi setiap kali fitur bertambah.

Hasil akhir tahap ini adalah dokumen riset dan rancangan arsitektur yang telah diverifikasi, bukan implementasi kode.

# 2. Research Philosophy

AI harus mengikuti prinsip berikut.

## 2.1 Reference, not replication

Semua proyek referensi diperlakukan sebagai sumber pembelajaran.

Jangan menyalin struktur internal, pola abstraksi, atau implementasi hanya karena proyek tersebut populer.

Setiap konsep harus dievaluasi berdasarkan:

1. Masalah yang diselesaikan.
2. Alasan konsep tersebut digunakan.
3. Keuntungan dan kekurangannya.
4. Kesesuaiannya dengan Go.
5. Biaya runtime dan kompleksitas pemeliharaan.
6. Alternatif yang tersedia.
7. Risiko jika konsep tersebut diadopsi.

## 2.2 Evidence-based engineering

Semua keputusan teknis harus berdasarkan bukti.

AI wajib membedakan:

- Fakta dari dokumentasi resmi.
- Fakta dari source code.
- Perilaku yang ditemukan melalui pengujian.
- Interpretasi hasil riset.
- Rekomendasi arsitektur.
- Asumsi yang belum diverifikasi.

Jangan menyampaikan asumsi sebagai fakta.

## 2.3 Minimal complexity

Jangan membuat komponen hanya untuk memenuhi kesan modular.

Hindari:

- Abstraksi yang tidak memiliki kebutuhan konkret.
- Multiple runtime untuk menjalankan pekerjaan yang sama.
- Registry yang saling tumpang tindih.
- Multiple retry engine.
- Multiple task scheduler.
- Event bus tanpa kebutuhan yang jelas.
- Cache tanpa batas kapasitas atau lifecycle.
- Wrapper berlapis yang tidak memberikan manfaat.
- Interface untuk setiap struct tanpa alasan desain.

Setiap komponen baru harus memiliki tanggung jawab yang jelas dan tidak menduplikasi komponen lain.

## 2.4 Research before implementation

Tidak boleh mulai mengimplementasikan runtime, plugin system, command handler, atau fitur Telegram sebelum tahapan riset dan desain selesai serta mendapatkan persetujuan.

Prototype hanya boleh dibuat setelah ada persetujuan eksplisit untuk tahap tersebut.

# 3. Reference Projects

AI wajib mempelajari sumber berikut.

## 3.1 Kurigram

Repository: https://github.com/kurigram-org/kurigram

Documentation: https://docs.kurigram.org/

Peran: Referensi utama untuk mempelajari konsep API client modern yang berasal dari ekosistem Pyrogram.

Area investigasi:

- Client lifecycle.
- Authentication.
- Session management.
- Update handling.
- Message handlers.
- Filters.
- Command processing.
- Message abstraction.
- Chat dan User abstraction.
- Peer dan Entity resolution.
- Access hash handling.
- RPC error handling.
- FloodWait.
- Upload dan download.
- File references.
- Media operations.
- Async execution model.

Pertanyaan riset:

1. Bagaimana lifecycle client dikelola?
2. Bagaimana incoming updates diteruskan ke handlers?
3. Bagaimana filters dikomposisikan?
4. Bagaimana message dan entity direpresentasikan?
5. Bagaimana RPC errors ditangani?
6. Bagaimana session dan reconnect dikelola?
7. Bagaimana fitur media diimplementasikan?
8. Abstraksi mana yang cocok diterapkan pada Go?
9. Abstraksi mana yang sebaiknya tidak diadopsi?

Output: Kurigram API and Architecture Study.

## 3.2 Pyrogram

Repository: https://github.com/pyrogram/pyrogram

Documentation: https://docs.pyrogram.org/

Peran: Referensi konsep dasar dan desain API user-facing.

Pyrogram juga harus dipelajari untuk memahami asal-usul berbagai pola API yang digunakan Kurigram.

Area investigasi:

- Public API design.
- Decorator-based handlers.
- Filters.
- Message methods.
- Client methods.
- Peer resolution.
- Session behavior.
- RPC abstraction.
- Media handling.
- Error model.

Catatan:

Pyrogram merupakan proyek yang tidak lagi aktif dipelihara. Jangan menjadikan status atau dokumentasinya sebagai bukti bahwa implementasi tertentu masih sesuai dengan Telegram API saat ini.

Periksa perubahan dan kompatibilitas melalui dokumentasi Telegram serta implementasi yang lebih baru.

Output: Pyrogram API Concept Study.

## 3.3 Ultroid

Repository: https://github.com/TeamUltroid/Ultroid

Peran: Referensi utama untuk UX dan feature organization.

Area investigasi:

- Plugin ecosystem.
- Command registration.
- Command decorators.
- Plugin loading.
- Help system.
- Assistant/bot integration.
- Localization.
- Settings.
- User-facing commands.
- Plugin dependencies.
- Error reporting.
- Interactive menus.
- Feature discovery.
- Administrative features.

Pertanyaan riset:

1. Bagaimana plugin ditemukan dan dimuat?
2. Bagaimana command didaftarkan?
3. Bagaimana help system dibentuk?
4. Bagaimana interaksi assistant dilakukan?
5. Bagaimana plugin mengakses client?
6. Bagaimana error plugin ditampilkan?
7. Bagaimana localization diorganisasikan?
8. Fitur mana yang memberikan nilai UX tinggi?
9. Fitur mana yang memiliki kompleksitas pemeliharaan terlalu besar?

Output: Ultroid Feature and UX Study.

## 3.4 Userge

Repository: https://github.com/UsergeTeam/Userge

Documentation: https://theuserge.github.io/

Peran: Referensi tambahan untuk plugin ecosystem, command conventions, dan utilitas userbot.

Area investigasi:

- Plugin organization.
- Plugin loading.
- Command decorators.
- PM Permit.
- AFK.
- Notes.
- Filters.
- Welcome.
- File management.
- Message utilities.
- Logging.
- User-facing diagnostics.
- Plugin lifecycle.

Pertanyaan riset:

1. Bagaimana plugin diorganisasikan?
2. Bagaimana command dan callback dikelola?
3. Bagaimana fitur utilitas dipisahkan?
4. Bagaimana plugin menggunakan shared services?
5. Bagaimana sistem menghindari konflik command?
6. Apa saja fitur yang dapat dijadikan standar UX?

Output: Userge Feature and Architecture Study.

## 3.5 gotd/td

Repository: https://github.com/gotd/td

Documentation: https://gotd.dev/

Peran: Fondasi utama untuk investigasi implementasi Telegram MTProto di Go.

Area investigasi:

- Telegram MTProto implementation.
- Client lifecycle.
- Authentication.
- Session storage.
- Update dispatcher.
- Update recovery.
- Peer management.
- Access hash.
- RPC calls.
- RPC errors.
- FloodWait.
- Middleware.
- File upload.
- File download.
- Message operations.
- Connection management.
- Context cancellation.
- Graceful shutdown.
- Concurrency behavior.

Pertanyaan riset:

1. Bagaimana gotd mengelola koneksi Telegram?
2. Bagaimana authorization dan session persistence dilakukan?
3. Bagaimana update dispatcher bekerja?
4. Bagaimana update recovery dilakukan?
5. Bagaimana peer dan access hash dikelola?
6. Bagaimana RPC error dan FloodWait direpresentasikan?
7. Bagaimana file transfer dijalankan?
8. Bagaimana lifecycle client dihentikan?
9. Apakah ada keterbatasan atau fitur yang belum didukung?
10. Bagian mana yang harus tetap menjadi tanggung jawab gotd?

Output: gotd/td Technical Foundation Study.

# 4. Official Telegram Documentation

Selain repository, AI wajib mempelajari dokumentasi resmi Telegram.

Primary references:

- https://core.telegram.org/api
- https://core.telegram.org/mtproto
- https://core.telegram.org/schema
- https://core.telegram.org/api/updates
- https://core.telegram.org/api/errors
- https://core.telegram.org/api/files
- https://core.telegram.org/api/auth

Area investigasi:

1. MTProto architecture.
2. Telegram authorization.
3. Session and authorization keys.
4. Updates and difference recovery.
5. Users, chats, channels, and peers.
6. Access hashes.
7. Message operations.
8. RPC errors.
9. FloodWait.
10. File references.
11. Upload/download protocol.
12. Telegram API limitations.

Dokumentasi resmi harus menjadi sumber utama ketika terdapat perbedaan antara implementasi library dan spesifikasi Telegram.

# 5. Research Workstreams

Riset dibagi menjadi beberapa workstream.

## R0 — Research Baseline and Repository Inventory

Tujuan:

Membangun baseline riset dan memastikan seluruh sumber yang akan dipelajari benar-benar tersedia dan relevan.

Aktivitas:

- Memeriksa repository resmi.
- Memeriksa branch dan release.
- Mengidentifikasi status maintenance.
- Memeriksa lisensi.
- Mengidentifikasi dokumentasi resmi.
- Memeriksa struktur source code.
- Mencatat commit atau release yang digunakan sebagai baseline.
- Mengidentifikasi dependency utama.

Deliverables:

- Reference Inventory.
- Source Reliability Assessment.
- License and Dependency Report.
- Research Baseline.

## R1 — Telegram MTProto Fundamentals

Tujuan:

Memahami protokol dan perilaku Telegram sebelum merancang runtime.

Aktivitas:

- Mempelajari authorization.
- Mempelajari updates.
- Mempelajari peers dan entities.
- Mempelajari access hash.
- Mempelajari RPC errors.
- Mempelajari FloodWait.
- Mempelajari message operations.
- Mempelajari file transfer.
- Mempelajari reconnect dan update recovery.

Deliverables:

- MTProto Fundamentals Document.
- Telegram Object Model.
- Update Lifecycle Diagram.
- RPC Error and FloodWait Analysis.
- Telegram Compatibility Considerations.

## R2 — Python Client API Research

Target: Kurigram dan Pyrogram.

Tujuan:

Memahami public API yang membuat userbot mudah dikembangkan.

Aktivitas:

- Membandingkan API.
- Membandingkan filters.
- Membandingkan handlers.
- Menganalisis message abstraction.
- Menganalisis client methods.
- Menganalisis session lifecycle.
- Mengidentifikasi pola API yang cocok untuk Go.

Deliverables:

- Python Client API Comparison.
- Go API Design Candidates.
- Adopt / Adapt / Reject Matrix.

## R3 — Userbot Feature and UX Research

Target: Ultroid dan Userge.

Tujuan:

Mengidentifikasi fitur dan pola interaksi pengguna yang layak diadopsi.

Aktivitas:

- Inventarisasi command.
- Inventarisasi plugin.
- Analisis help system.
- Analisis settings.
- Analisis localization.
- Analisis assistant integration.
- Analisis callback/menu.
- Analisis permission dan access control.
- Analisis plugin lifecycle.

Deliverables:

- Feature Inventory.
- UX Comparison.
- Plugin Ecosystem Analysis.
- Feature Priority Candidates.

## R4 — Go MTProto Foundation Research

Target: gotd/td.

Tujuan:

Memastikan kemampuan dan batasan gotd sebelum menentukan desain transport.

Aktivitas:

- Menganalisis package structure.
- Mempelajari client lifecycle.
- Mempelajari authorization.
- Mempelajari update dispatcher.
- Mempelajari session storage.
- Mempelajari peer resolution.
- Mempelajari RPC handling.
- Mempelajari media operations.
- Menganalisis concurrency dan resource ownership.

Deliverables:

- gotd Technical Assessment.
- Integration Boundary Proposal.
- Capability and Limitation Matrix.

## R5 — Cross-Reference Architecture Analysis

Tujuan:

Menggabungkan temuan dari seluruh referensi.

Aktivitas:

- Membandingkan pola API.
- Membandingkan lifecycle.
- Membandingkan plugin systems.
- Membandingkan event handling.
- Membandingkan error handling.
- Mengidentifikasi konsep yang saling bertentangan.
- Menentukan konsep yang harus diadaptasi.
- Mengidentifikasi kebutuhan desain yang belum dipenuhi referensi.

Deliverables:

- Cross-Reference Analysis.
- Architecture Decision Candidates.
- Adopt / Adapt / Reject Report.

## R6 — Go Userbot Architecture Proposal

Tujuan:

Menghasilkan desain arsitektur yang siap direview sebelum implementasi.

Area desain:

### A. Telegram Transport

- gotd integration.
- Client lifecycle.
- Session management.
- Update delivery.
- Peer resolution.
- RPC boundary.
- Error handling.
- FloodWait coordination.
- Media operations.

### B. Runtime

- Update classification.
- Context construction.
- Middleware.
- Command dispatch.
- Handler lifecycle.
- Permission checking.
- Task execution.
- Cancellation.
- Shutdown.

### C. Plugin System

- Plugin discovery.
- Registration.
- Command metadata.
- Handler registration.
- Plugin dependencies.
- Plugin lifecycle.
- Shared services.
- Plugin error isolation.
- Compatibility strategy.

### D. User Experience

- Command syntax.
- Prefix management.
- Aliases.
- Help.
- Settings.
- Localization.
- Menus.
- Callback handling.
- Assistant integration.

### E. Persistence

- Configuration.
- Session storage.
- Plugin settings.
- User-defined data.
- Job persistence if required.

### F. Operations

- Logging.
- Diagnostics.
- Error reporting.
- Resource accounting.
- Runtime shutdown.
- Recovery.
- Security.

Deliverables:

- Proposed Architecture.
- Component Responsibility Matrix.
- Dependency Graph.
- Runtime Lifecycle Diagram.
- Update Processing Diagram.
- Plugin Lifecycle Diagram.
- Data Ownership Model.
- Architecture Decision Records.

# 6. Architecture Evaluation Criteria

Semua kandidat arsitektur wajib dievaluasi berdasarkan kriteria berikut.

| Criteria | Evaluation Target |
|---|---|
| Simplicity | Tidak ada kompleksitas tanpa kebutuhan |
| Performance | Overhead runtime rendah |
| Memory | Penggunaan memori predictable |
| Concurrency | Aman dan terkendali |
| Reliability | Recovery dan error handling jelas |
| Maintainability | Mudah dipahami dan diperluas |
| Extensibility | Plugin dapat berkembang |
| Testability | Komponen dapat diuji |
| Security | Credential dan session terlindungi |
| Compatibility | Mengikuti perubahan Telegram |
| Observability | Masalah dapat didiagnosis |
| Resource ownership | Lifecycle dan kepemilikan jelas |

Jangan memberikan skor tanpa alasan teknis dan bukti pendukung.

# 7. Proposed Architectural Principles

Prinsip berikut merupakan hipotesis desain awal yang harus diuji selama riset, bukan keputusan final sebelum validasi.

## 7.1 Transport independence

Plugin tidak boleh terikat langsung dengan detail implementasi gotd.

Namun jangan membuat transport abstraction yang terlalu luas tanpa kebutuhan konkret.

## 7.2 Explicit ownership

Setiap resource harus memiliki pemilik dan lifecycle yang jelas.

Termasuk:

- Telegram client.
- Session.
- Update handlers.
- Plugin instances.
- Goroutines.
- Background tasks.
- Database connections.
- Temporary files.
- Cached entities.

## 7.3 Bounded resource consumption

Setiap komponen yang menyimpan state atau menjalankan pekerjaan harus memiliki batas yang dapat dijelaskan.

Perhatikan:

- Goroutine growth.
- Queue capacity.
- Cache cardinality.
- Worker limits.
- Concurrent RPC.
- Database connections.
- Temporary storage.

## 7.4 Single responsibility for execution

Jangan membuat beberapa sistem yang memiliki tanggung jawab eksekusi, retry, scheduling, atau resource admission yang sama.

Jika suatu kebutuhan sudah ditangani oleh komponen yang ada, evaluasi reuse terlebih dahulu.

## 7.5 Plugin isolation

Plugin harus menggunakan API yang terkontrol.

Plugin tidak boleh memperoleh akses bebas terhadap seluruh internal runtime tanpa kebutuhan yang dapat dibenarkan.

## 7.6 Predictable lifecycle

Startup, initialization, registration, activation, deactivation, dan shutdown harus memiliki urutan yang jelas.

## 7.7 No premature optimization

Optimasi harus berdasarkan benchmark, profiling, atau bukti bottleneck.

Jangan memperkenalkan pool, cache, custom scheduler, atau lock-free structure hanya karena terlihat lebih cepat.

# 8. AI Research Rules

Aturan ini wajib dipatuhi oleh AI selama proses riset.

### Rule 1 — Verify source first

Selalu periksa sumber terbaru sebelum menyimpulkan sesuatu.

Jangan hanya mengandalkan README atau artikel lama.

### Rule 2 — Inspect actual implementation

Untuk keputusan arsitektur, baca source code yang relevan.

Dokumentasi public API tidak selalu menjelaskan perilaku internal.

### Rule 3 — No fabricated findings

Jika informasi tidak ditemukan atau tidak dapat diverifikasi, nyatakan secara eksplisit.

### Rule 4 — Record evidence

Setiap temuan penting harus memiliki:

- Nama repository.
- File atau package.
- Commit/release baseline.
- Dokumentasi atau source reference.
- Penjelasan perilaku.
- Interpretasi.
- Rekomendasi.

### Rule 5 — Separate facts and recommendations

Jangan mencampur fakta implementasi dengan opini arsitektur.

### Rule 6 — No premature coding

Jangan membuat atau mengubah source code produksi selama workstream riset.

### Rule 7 — No unnecessary dependencies

Setiap dependency baru harus memiliki alasan, manfaat, biaya, dan alternatif.

### Rule 8 — Respect upstream ownership

Jangan fork atau memodifikasi dependency hanya karena ada cara yang lebih mudah.

Periksa apakah kebutuhan dapat diselesaikan melalui public API atau extension point.

### Rule 9 — License compliance

Periksa lisensi setiap reference project dan dependency.

Jangan mengasumsikan bahwa penggunaan konsep, penyalinan kode, dan distribusi hasil memiliki konsekuensi lisensi yang sama.

### Rule 10 — Document negative findings

Catat juga hal yang tidak layak diadopsi dan alasannya.

### Rule 11 — Avoid duplicated architecture

Setiap komponen yang diusulkan harus dibandingkan dengan komponen lain untuk mendeteksi tanggung jawab yang tumpang tindih.

### Rule 12 — No CI activity unless requested

Jangan melakukan polling atau investigasi CI yang tidak diperlukan untuk riset.

# 9. AI Research Execution Instructions

AI harus bekerja secara bertahap.

Untuk setiap workstream:

1. Periksa sumber dan baseline.
2. Buat daftar pertanyaan teknis.
3. Identifikasi file, package, dokumentasi, dan implementasi yang relevan.
4. Lakukan inspeksi.
5. Catat bukti.
6. Bandingkan dengan referensi lain jika diperlukan.
7. Evaluasi kelebihan dan kekurangan.
8. Buat rekomendasi.
9. Dokumentasikan ketidakpastian.
10. Lakukan self-review sebelum menyatakan selesai.

Jangan menganggap suatu workstream selesai hanya karena semua file sudah dibaca.

Selesai berarti pertanyaan riset telah dijawab atau keterbatasan investigasinya telah didokumentasikan.

## Required Research Report Format

Setiap laporan wajib menggunakan struktur berikut:

1. Executive Summary.
2. Research Scope.
3. Baseline and Sources.
4. Technical Findings.
5. Source Code Evidence.
6. Architecture Analysis.
7. Performance and Resource Considerations.
8. Security Considerations.
9. Adopt / Adapt / Reject Decisions.
10. Known Limitations.
11. Unresolved Questions.
12. Recommendations.
13. Conclusion.

# 10. Expected Final Deliverables

Sebelum development dimulai, seluruh dokumen berikut harus tersedia.

| ID | Document | Requirement |
|---|---|---|
| D01 | Research Baseline | Required |
| D02 | MTProto Fundamentals | Required |
| D03 | Pyrogram/Kurigram Comparison | Required |
| D04 | Ultroid Feature Study | Required |
| D05 | Userge Feature Study | Required |
| D06 | gotd Technical Assessment | Required |
| D07 | Feature Inventory | Required |
| D08 | Cross-Reference Analysis | Required |
| D09 | Architecture Proposal | Required |
| D10 | Component Responsibility Matrix | Required |
| D11 | Dependency and License Assessment | Required |
| D12 | Resource and Performance Strategy | Required |
| D13 | Security and Reliability Strategy | Required |
| D14 | Architecture Decision Records | Required |
| D15 | Development Roadmap | Required |

# 11. Research Completion Criteria

Research belum boleh dianggap selesai sampai:

- Semua reference project utama telah diperiksa.
- Perbedaan Pyrogram dan Kurigram dipahami.
- Pola UX Ultroid dan Userge telah diinventarisasi.
- Kemampuan dan batasan gotd telah dievaluasi.
- Telegram MTProto fundamentals telah dipahami.
- Feature inventory telah dibuat.
- Architecture proposal telah disusun.
- Component ownership telah ditentukan.
- Dependency dan lisensi telah dievaluasi.
- Resource management telah dibahas.
- Security dan reliability telah dibahas.
- Semua keputusan penting memiliki alasan.
- Ketidakpastian dan pertanyaan yang belum terjawab telah dicatat.
- Tidak ada konflik arsitektur kritis yang belum diselesaikan.

# 12. Final AI Instruction

Bertindak sebagai:

- Senior Go Software Architect.
- Telegram MTProto Engineer.
- Distributed Systems Engineer.
- Performance Engineer.
- Security Reviewer.
- Technical Researcher.

Tugas utama adalah melakukan riset teknis mendalam untuk merancang fondasi userbot Telegram baru menggunakan Go.

Jangan memulai dari implementasi.

Jangan berasumsi bahwa arsitektur userbot Python harus direplikasi.

Jangan menganggap gotd harus membungkus seluruh kebutuhan aplikasi.

Jangan menambahkan komponen hanya untuk menciptakan modularitas.

Prioritaskan pemahaman perilaku Telegram, kualitas UX, batas tanggung jawab, kesederhanaan runtime, dan efisiensi resource.

Setiap keputusan harus memiliki bukti, alasan, konsekuensi, dan alternatif.

Jika menemukan desain yang lebih baik daripada pola referensi, jelaskan perbedaannya dan alasan memilihnya.

**Prioritas tertinggi adalah menghasilkan desain yang benar, sederhana, efisien, aman, dan dapat berkembang dalam jangka panjang.**

Research phase harus diselesaikan dan direview sebelum development phase mendapatkan persetujuan.

---

**End of Document**