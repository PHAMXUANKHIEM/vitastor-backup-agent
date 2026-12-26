# Agent của Vitastor Backup

Agent backup các thư mục bạn chọn trên một máy Linux hoặc Windows về console Vitastor Backup trong mạng nội bộ. Bạn quyết định console được backup thư mục nào trên máy đó.

Trên Linux, agent chạy bằng tài khoản `vitastor-backup-agent`, không chạy bằng root. Khi bạn chọn thư mục, agent được cấp quyền đọc mọi file để backup đủ file của các tài khoản khác. Agent không ghi được vào các thư mục này, và chỉ gửi file trong những thư mục bạn cho phép.

Trên Windows, agent là dịch vụ `VitastorBackupAgent`. Dịch vụ chạy bằng LocalSystem vì VSS cần tài khoản này, nhưng chỉ giữ ba quyền: đọc file để backup, đi qua thư mục và gọi VSS.

## Cài đặt

- Linux: Ubuntu hoặc Debian có systemd, amd64 hoặc i386.
- Windows: Windows 10, Windows Server 2016 trở lên, 64-bit hoặc 32-bit.

Bản 0.5.0 đã được thử đến đâu:

- Linux amd64: đã thử trên Ubuntu 24.04, gồm cài đặt, giao diện, backup, khôi phục, nâng từ 0.4.0, cập nhật và tự quay về bản cũ.
- Windows 64-bit: **chưa chạy trên máy Windows thật**. Cài đặt, backup, khôi phục, cập nhật, quay về bản cũ và gỡ cài đặt đã chạy trong Wine, bằng một bản build bỏ vài bước mà Wine không hỗ trợ. Cửa sổ WebView2, bước mở khoá bằng quyền quản trị và VSS chưa được thử ở bản này. Lần chạy gần nhất trên Windows Server 2022 là bản 0.3.0, khi chưa có giao diện.
- Các bản 32-bit cho Linux và Windows: chưa được chạy thử.

Trên console, Admin mở trang **Máy chủ cài agent** và chọn **Thêm máy chủ**. Console hiện lệnh cài đặt, mã ghi danh và chuỗi kết nối. Mã và chuỗi dùng một lần và hết hạn sau 30 phút.

### Cài bằng giao diện

Trên Windows:

1. Tải file `.exe` ở trang **Tải agent** của console và nhấp đúp để mở. File chưa có chữ ký số nên Windows có thể cảnh báo.
2. Chọn **Cài đặt** và đồng ý khi Windows hỏi quyền quản trị.
3. Dán chuỗi kết nối, rồi chọn thư mục cần backup.

Trên Ubuntu hoặc Debian:

1. Tải gói `.deb`, rồi chạy `sudo apt install ./vitastor-backup-agent_0.5.0_amd64.deb`.
2. Mở **Vitastor Backup Agent** trong danh sách ứng dụng, hoặc chạy `sudo vita-agent ui`.
3. Dán chuỗi kết nối, rồi chọn thư mục cần backup.

### Cài bằng lệnh

1. Sao chép lệnh cài đặt cho Linux hoặc Windows và mã ghi danh từ console.
2. Chạy lệnh đó trên máy cần backup. Trên Windows, mở PowerShell bằng **Run as administrator**.
3. Dán mã khi máy hỏi.
4. Nhấn Enter để backup các thư mục được đề xuất, hoặc nhập danh sách khác.

Bản backup đầu tiên chạy ngay. Khi xong, màn hình hiện số file và link để xem chúng trên console. Nếu bị ngắt giữa chừng, chạy `sudo vita-agent` để làm tiếp. Trên Windows, chạy lệnh này bằng quyền quản trị:

```powershell
& "$env:ProgramFiles\VitaAgent\vita-agent.exe"
```

Trang **Tải agent** trên console có file cài cho từng hệ điều hành. Trang **Hướng dẫn CLI** có lệnh kiểm tra SHA-256 và cài từ file đã tải. File cho Windows chưa có chữ ký số nên Windows có thể cảnh báo khi mở.

## Giao diện

Giao diện xem trạng thái, chọn thư mục, backup ngay, khôi phục một thư mục và cập nhật agent. Đóng giao diện không dừng backup.

Trên Windows, mở **Vitastor Backup Agent** trong Start menu. Biểu tượng cạnh đồng hồ có dấu đỏ khi backup cần được kiểm tra. Tài khoản thường chỉ xem được trạng thái. Đổi cài đặt, khôi phục hoặc cập nhật cần quyền quản trị, và Windows hỏi quyền đó khi bạn mở khoá. Cửa sổ cần Microsoft Edge WebView2. Máy chưa có WebView2 thì dùng Microsoft Edge.

Trên Linux, `sudo vita-agent ui` in ra một đường dẫn `http://127.0.0.1:18780/open?key=…`. Đường dẫn chỉ dùng được trên chính máy đó, bởi root và tài khoản đã chạy lệnh. Giao diện tự đóng sau 10 phút không dùng. Nhấn Ctrl+C để đóng ngay.

Với máy chủ không có màn hình, mở SSH tunnel từ máy của bạn:

```sh
ssh -L 18780:127.0.0.1:18780 tên@máy-chủ
sudo vita-agent ui
```

Lệnh thứ hai chạy trên máy chủ, trong phiên SSH vừa mở bằng cùng tài khoản. Mở đường dẫn hiện ra trong trình duyệt trên máy của bạn. Nếu lệnh in ra cổng khác 18780, mở lại tunnel với cổng đó.

## Cập nhật agent

Chọn **Cập nhật** trong giao diện. Agent tải bản mới nhất từ console đã ghi danh, kiểm tra SHA-256 rồi cài. Nếu bản mới không kết nối được console trong 90 giây, agent tự cài lại bản cũ. Chỉ người ngồi tại máy bắt đầu được việc này, console không ra lệnh cập nhật được. Giao diện cập nhật được máy cài từ gói `.deb` và máy Windows.

Để cập nhật lên 0.5.0 từ bản cũ hơn, cài file mới như lần đầu. Máy giữ nguyên danh tính và thư mục.

## File trên Windows

- Trước mỗi lần backup, agent tạo một bản chụp VSS cho từng ổ, nên đọc được file đang mở và đang bị khoá. Xong lượt, agent xoá bản chụp. Ổ không hỗ trợ VSS, ví dụ FAT32, được đọc trực tiếp, và lượt backup báo lỗi nếu có file đang bị khoá.
- Agent backup nội dung, giờ sửa và thuộc tính chỉ đọc của file. Quyền truy cập (ACL), alternate data stream và các thuộc tính khác không được backup.
- Symbolic link và junction được ghi lại, nội dung phía sau thì không. Agent bỏ qua `pagefile.sys`, `swapfile.sys`, `hiberfil.sys`, `DumpStack.log.tmp` và `System Volume Information` ở gốc ổ đĩa.
- File OneDrive chưa tải về máy làm lượt backup báo lỗi. Tải file về hoặc loại trừ file đó.
- Agent không backup ổ mạng.

## Lấy lại file

Admin mở máy trong trang **Máy chủ cài agent**, rồi chọn **Duyệt file** ở bản backup cần dùng. Có hai cách:

- Tải về trình duyệt: từng file, hoặc cả thư mục trong một file ZIP.
- Khôi phục về máy, cần agent 0.4.0 trở lên: chọn **Khôi phục về máy chủ** và chạy lệnh hiện ra trên máy bằng quyền quản trị.

```sh
sudo vita-agent restore MÃ /khoi-phuc
```

Lệnh ghi vào một thư mục chưa có hoặc đang trống và không ghi đè file nào. Mỗi file được so SHA-256 với bản backup. File hỏng bị bỏ qua và được liệt kê ở cuối. Nếu mất mạng, lệnh tự làm tiếp. Nếu lệnh bị dừng hẳn, xoá thư mục đó rồi chạy lại.

Trên Linux, file và thư mục có lại chủ sở hữu, quyền và giờ sửa. Khi khôi phục cả bản backup, chỉ root mở được thư mục ngoài cùng. Trên Windows, file có lại giờ sửa và thuộc tính chỉ đọc, và chỉ SYSTEM và nhóm Administrators mở được thư mục khôi phục. Khôi phục chưa được chạy thử trên máy Windows thật.

Dịch vụ agent vẫn chỉ đọc. Chỉ lệnh này, do quản trị viên của máy chạy, mới ghi file.

## Vận hành

- Xem trạng thái và lần backup gần nhất: `sudo vita-agent`.
- Đổi thư mục được phép backup: `sudo vita-agent folders`.
- Trên Windows, thay `sudo vita-agent` bằng `& "$env:ProgramFiles\VitaAgent\vita-agent.exe"`.
- Đổi lịch và số bản giữ lại: Admin chọn **Sửa** ở trang của máy trên console.
- Xem log trên Linux: `journalctl -u vitastor-backup-agent.service`.
- Xem log trên Windows: `Get-WinEvent -ProviderName VitastorBackupAgent -MaxEvents 20`.
- Khoá riêng của máy nằm trong `/var/lib/vitastor-backup-agent/identity.json` hoặc `C:\ProgramData\VitastorBackupAgent\identity.json`. Không chép file này sang máy khác.
- Để ghi danh lại, nhờ Admin chọn **Thu hồi** trong trang **Máy chủ cài agent** và cấp mã mới, rồi chạy `sudo vita-agent`.
- Nâng cấp bản 0.1.0: Admin mở trang của máy, chọn **Sửa** và gửi cho bạn lệnh cập nhật. Máy giữ nguyên danh tính và thư mục.

## Gỡ agent

Trên Linux:

1. Nhờ Admin chọn **Thu hồi** trong trang **Máy chủ cài agent**.
2. Chạy `sudo apt remove vitastor-backup-agent`. Gói giữ lại cấu hình và khoá để dùng khi cài lại.
3. Nếu không dùng lại máy này, xoá `/etc/vitastor-backup-agent` và `/var/lib/vitastor-backup-agent`.

Trên Windows, sau khi Admin thu hồi máy, gỡ **Vitastor Backup Agent** trong danh sách ứng dụng của Windows, hoặc chạy bằng quyền quản trị:

```powershell
& "$env:ProgramFiles\VitaAgent\vita-agent.exe" uninstall
```

Lệnh này giữ lại cấu hình và khoá. Nếu không dùng lại máy này, xoá `C:\ProgramData\VitastorBackupAgent` và `C:\Program Files\VitaAgent`.

## Build từ mã nguồn

Cần Go 1.27 trở lên và `make`.

```sh
make test
make packages VERSION=0.5.0
```

Bốn file cho Linux và Windows nằm trong `build/`. Bước build file `.exe` tải `go-winres` để gắn biểu tượng. Để build một file, dùng `make deb ARCH=i386` hoặc `make exe ARCH=386`. Trên máy có `rpmbuild`, lệnh `make rpm VERSION=0.5.0` tạo gói RPM. Gói RPM chưa được cài thử.

Giao thức giữa agent và console: [spec/agent-v1.md](spec/agent-v1.md).
