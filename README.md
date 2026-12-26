# Agent của Vitastor Backup

Agent backup các thư mục bạn chọn trên một máy Linux hoặc Windows về console Vitastor Backup trong mạng nội bộ. Bạn quyết định console được backup thư mục nào trên máy đó.

Trên Linux, agent chạy bằng tài khoản `vitastor-backup-agent`, không chạy bằng root. Khi bạn chọn thư mục, agent được cấp quyền đọc mọi file để backup đủ file của các tài khoản khác. Agent không ghi được vào các thư mục này, và chỉ gửi file trong những thư mục bạn cho phép.

Trên Windows, agent là dịch vụ `VitastorBackupAgent`. Dịch vụ chạy bằng LocalSystem vì VSS cần tài khoản này, nhưng chỉ giữ ba quyền: đọc file để backup, đi qua thư mục và gọi VSS.

## Cài đặt

- Linux: Ubuntu hoặc Debian có systemd, amd64 hoặc i386.
- Windows: Windows 10, Windows Server 2016 trở lên, 64-bit hoặc 32-bit.

Gói amd64 đã thử trên Ubuntu 20.04 và 24.04 ở bản 0.2.0. Bản Windows 64-bit đã thử trên Windows Server 2022 ở bản 0.3.0. Lệnh khôi phục đã thử trên Ubuntu 24.04 ở bản 0.4.0. Các bản 32-bit cho Linux và Windows chưa được chạy thử.

1. Trên console, Admin mở trang **Máy**, chọn **Thêm máy**, rồi sao chép lệnh cài đặt cho Linux hoặc Windows và mã ghi danh. Mã dùng một lần và hết hạn sau 30 phút.
2. Chạy lệnh đó trên máy cần backup. Trên Windows, mở PowerShell bằng **Run as administrator**.
3. Dán mã khi máy hỏi.
4. Nhấn Enter để backup các thư mục được đề xuất, hoặc nhập danh sách khác.

Bản backup đầu tiên chạy ngay. Khi xong, màn hình hiện số file và link để xem chúng trên console. Nếu bị ngắt giữa chừng, chạy `sudo vita-agent` để làm tiếp. Trên Windows, chạy lệnh này bằng quyền quản trị:

```powershell
& "$env:ProgramFiles\VitaAgent\vita-agent.exe"
```

Trang **Tải agent** trên console có file cài cho từng hệ điều hành. Trang **Hướng dẫn CLI** có lệnh kiểm tra SHA-256 và cài từ file đã tải. File cho Windows chưa có chữ ký số nên Windows có thể cảnh báo khi mở.

## File trên Windows

- Trước mỗi lần backup, agent tạo một bản chụp VSS cho từng ổ, nên đọc được file đang mở và đang bị khoá. Xong lượt, agent xoá bản chụp. Ổ không hỗ trợ VSS, ví dụ FAT32, được đọc trực tiếp, và lượt backup báo lỗi nếu có file đang bị khoá.
- Agent backup nội dung, giờ sửa và thuộc tính chỉ đọc của file. Quyền truy cập (ACL), alternate data stream và các thuộc tính khác không được backup.
- Symbolic link và junction được ghi lại, nội dung phía sau thì không. Agent bỏ qua `pagefile.sys`, `swapfile.sys`, `hiberfil.sys`, `DumpStack.log.tmp` và `System Volume Information` ở gốc ổ đĩa.
- File OneDrive chưa tải về máy làm lượt backup báo lỗi. Tải file về hoặc loại trừ file đó.
- Agent không backup ổ mạng.

## Lấy lại file

Admin mở máy trong trang **Máy**, rồi chọn **Duyệt file** ở bản backup cần dùng. Có hai cách:

- Tải về trình duyệt: từng file, hoặc cả thư mục trong một file ZIP.
- Khôi phục về máy, cần agent 0.4.0 trở lên: chọn **Khôi phục về máy chủ** và chạy lệnh hiện ra trên máy bằng quyền quản trị.

```sh
sudo vita-agent restore MÃ /khoi-phuc
```

Lệnh ghi vào một thư mục chưa có hoặc đang trống và không ghi đè file nào. Mỗi file được so SHA-256 với bản backup. File hỏng bị bỏ qua và được liệt kê ở cuối. Nếu mất mạng, lệnh tự làm tiếp. Nếu lệnh bị dừng hẳn, xoá thư mục đó rồi chạy lại.

Trên Linux, file và thư mục có lại chủ sở hữu, quyền và giờ sửa. Khi khôi phục cả bản backup, chỉ root mở được thư mục ngoài cùng. Trên Windows, file có lại giờ sửa và thuộc tính chỉ đọc, và chỉ SYSTEM và nhóm Administrators mở được thư mục khôi phục. Lệnh khôi phục chưa được chạy thử trên Windows.

Dịch vụ agent vẫn chỉ đọc. Chỉ lệnh này, do quản trị viên của máy chạy, mới ghi file.

## Vận hành

- Xem trạng thái và lần backup gần nhất: `sudo vita-agent`.
- Đổi thư mục được phép backup: `sudo vita-agent folders`.
- Trên Windows, thay `sudo vita-agent` bằng `& "$env:ProgramFiles\VitaAgent\vita-agent.exe"`.
- Đổi lịch và số bản giữ lại: Admin chọn **Sửa** ở trang của máy trên console.
- Xem log trên Linux: `journalctl -u vitastor-backup-agent.service`.
- Xem log trên Windows: `Get-WinEvent -ProviderName VitastorBackupAgent -MaxEvents 20`.
- Khoá riêng của máy nằm trong `/var/lib/vitastor-backup-agent/identity.json` hoặc `C:\ProgramData\VitastorBackupAgent\identity.json`. Không chép file này sang máy khác.
- Để ghi danh lại, nhờ Admin chọn **Thu hồi** trong trang **Máy** và cấp mã mới, rồi chạy `sudo vita-agent`.
- Nâng cấp trên Windows: chạy lại lệnh cài đặt. Máy giữ nguyên danh tính và thư mục.
- Nâng cấp bản 0.1.0: Admin mở trang của máy, chọn **Sửa** và gửi cho bạn lệnh cập nhật. Máy giữ nguyên danh tính và thư mục.

## Gỡ agent

Trên Linux:

1. Nhờ Admin chọn **Thu hồi** trong trang **Máy**.
2. Chạy `sudo apt remove vitastor-backup-agent`. Gói giữ lại cấu hình và khoá để dùng khi cài lại.
3. Nếu không dùng lại máy này, xoá `/etc/vitastor-backup-agent` và `/var/lib/vitastor-backup-agent`.

Trên Windows, sau khi Admin thu hồi máy, chạy bằng quyền quản trị:

```powershell
& "$env:ProgramFiles\VitaAgent\vita-agent.exe" uninstall
```

Lệnh này giữ lại cấu hình và khoá. Nếu không dùng lại máy này, xoá `C:\ProgramData\VitastorBackupAgent` và `C:\Program Files\VitaAgent`.

## Build từ mã nguồn

Cần Go 1.27 trở lên và `make`.

```sh
make test
make packages VERSION=0.4.0
```

Bốn file cho Linux và Windows nằm trong `build/`. Để build một file, dùng `make deb ARCH=i386` hoặc `make exe ARCH=386`. Trên máy có `rpmbuild`, lệnh `make rpm VERSION=0.4.0` tạo gói RPM. Gói RPM chưa được cài thử.

Giao thức giữa agent và console: [spec/agent-v1.md](spec/agent-v1.md).
