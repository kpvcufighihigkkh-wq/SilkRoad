package service

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"strings"

	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"

	"github.com/yourusername/igh-silkroad/internal/database/ent"
	"github.com/yourusername/igh-silkroad/internal/database/ent/user"
)

// UserService 用户服务
type UserService struct {
	client *ent.Client
}

// NewUserService 创建用户服务
func NewUserService(client *ent.Client) *UserService {
	return &UserService{
		client: client,
	}
}

// CreateUserRequest 创建用户请求
type CreateUserRequest struct {
	Username string `json:"username" binding:"required,min=3,max=50"`
	Password string `json:"password" binding:"required,min=6"`
	RealName string `json:"real_name" binding:"required"`
	Role     string `json:"role" binding:"required"`
	Email    string `json:"email"`
	Phone    string `json:"phone"`
}

// UpdateUserRequest 更新用户请求
//
// Role 用指针以区分「未提供」与「显式空串」：
//
//	nil      → 不改角色
//	&"admin" → 改角色为 admin
//	&""      → 非法，返回参数错误
//
// 用值类型时二者都会被 encoding/json 解析成空串，无法区分，
// 前端只改姓名的请求会意外清空角色。
//
// IsActive 同理用指针区分「未提供」与「显式设置」：
//
//	nil     → 不改启用状态
//	&true   → 启用
//	&false  → 停用
//
// 用值类型时缺省会解析成 false，前端只改姓名的请求会把目标账号静默停用
// （此后该用户登录得到 ErrUserInactive），与 Role 是同一个失效模式。
//
// Email 与 Phone 同样是三态：
//
//	nil    → 不改
//	&"x"   → 设为 x
//	&""    → 清空
//
// 用值类型时「不传」与「传空串」都解析成空串，管理员无法把一个已填的
// 邮箱改回空 —— 管理界面的「清除」操作因此无法实现。
type UpdateUserRequest struct {
	RealName string  `json:"real_name"`
	Email    *string `json:"email"`
	Phone    *string `json:"phone"`
	Role     *string `json:"role"`
	IsActive *bool   `json:"is_active"`
}

// ChangePasswordRequest 修改密码请求
type ChangePasswordRequest struct {
	OldPassword string `json:"old_password" binding:"required"`
	NewPassword string `json:"new_password" binding:"required,min=6"`
}

// ResetPasswordRequest 管理员重置他人密码请求。
//
// 只要新密码、不要旧密码：这是管理员代操作，管理员不知道也不该知道
// 目标用户的旧密码。授权依据是 callerRole，不是旧密码。
type ResetPasswordRequest struct {
	NewPassword string `json:"new_password" binding:"required,min=6"`
}

// UserResponse 用户响应
type UserResponse struct {
	ID        string `json:"id"`
	Username  string `json:"username"`
	RealName  string `json:"real_name"`
	Role      string `json:"role"`
	Email     string `json:"email,omitempty"`
	Phone     string `json:"phone,omitempty"`
	IsActive  bool   `json:"is_active"`
	CreatedAt string `json:"created_at"`
	UpdatedAt string `json:"updated_at"`
}

// CreateUser 创建用户。
//
// callerRole 是发起请求者的角色。校验「目标角色不得高于调用者」——
// 缺少这道校验时，任何已登录用户都能创建一个 admin 账号完成提权。
func (s *UserService) CreateUser(ctx context.Context, callerRole string, req *CreateUserRequest) (*UserResponse, error) {
	if !IsRoleHigherOrEqual(callerRole, req.Role) {
		return nil, ErrRoleTooHigh
	}

	// 检查用户名是否已存在
	exists, err := s.client.User.Query().
		Where(user.UsernameEQ(req.Username)).
		Exist(ctx)

	if err != nil {
		return nil, err
	}

	if exists {
		return nil, ErrUserExists
	}

	// 加密密码
	//
	// bcrypt 是慢哈希且自带随机盐；GenerateFromPassword 失败时不要带着空哈希
	// 继续建号，否则会落一个谁都登录不了的账号。
	passwordHash, err := hashPassword(req.Password)
	if err != nil {
		return nil, err
	}

	builder := s.client.User.Create().
		SetUsername(req.Username).
		SetPasswordHash(passwordHash).
		SetFullName(req.RealName).
		SetRole(user.Role(req.Role)).
		SetIsActive(true)

	if req.Email != "" {
		builder.SetEmail(req.Email)
	}

	if req.Phone != "" {
		builder.SetPhone(req.Phone)
	}

	u, err := builder.Save(ctx)
	if err != nil {
		return nil, err
	}

	return s.toUserResponse(u), nil
}

// GetUser 获取用户详情
func (s *UserService) GetUser(ctx context.Context, id string) (*UserResponse, error) {
	userID, err := uuid.Parse(id)
	if err != nil {
		return nil, err
	}

	u, err := s.client.User.Get(ctx, userID)
	if err != nil {
		return nil, err
	}

	return s.toUserResponse(u), nil
}

// GetUserByUsername 根据用户名获取用户
func (s *UserService) GetUserByUsername(ctx context.Context, username string) (*ent.User, error) {
	return s.client.User.Query().
		Where(user.UsernameEQ(username)).
		Only(ctx)
}

// ListUsers 查询用户列表
func (s *UserService) ListUsers(ctx context.Context, page, pageSize int, role string) ([]*UserResponse, int, error) {
	query := s.client.User.Query()

	// 过滤条件
	if role != "" {
		query = query.Where(user.RoleEQ(user.Role(role)))
	}

	// 查询总数
	total, err := query.Count(ctx)
	if err != nil {
		return nil, 0, err
	}

	// 分页查询
	users, err := query.
		Offset((page - 1) * pageSize).
		Limit(pageSize).
		Order(ent.Desc("created_at")).
		All(ctx)

	if err != nil {
		return nil, 0, err
	}

	var result []*UserResponse
	for _, u := range users {
		result = append(result, s.toUserResponse(u))
	}

	return result, total, nil
}

// UpdateUser 更新用户信息
func (s *UserService) UpdateUser(ctx context.Context, id, callerRole string, req *UpdateUserRequest) error {
	userID, err := uuid.Parse(id)
	if err != nil {
		return err
	}

	builder := s.client.User.UpdateOneID(userID)

	if req.RealName != "" {
		builder.SetFullName(req.RealName)
	}

	// Email / Phone 为 nil 表示不改；非 nil 时写入（含空串 = 清空）。
	if req.Email != nil {
		builder.SetEmail(*req.Email)
	}

	if req.Phone != nil {
		builder.SetPhone(*req.Phone)
	}

	// IsActive 为 nil 表示不改启用状态；非 nil 时才显式设置。
	if req.IsActive != nil {
		builder.SetIsActive(*req.IsActive)
	}

	// Role 为 nil 表示不改角色；非 nil 时必须校验。
	if req.Role != nil {
		if !IsRoleHigherOrEqual(callerRole, *req.Role) {
			return ErrRoleTooHigh
		}
		builder.SetRole(user.Role(*req.Role))
	}

	return builder.Exec(ctx)
}

// ChangePassword 修改密码
func (s *UserService) ChangePassword(ctx context.Context, id string, req *ChangePasswordRequest) error {
	userID, err := uuid.Parse(id)
	if err != nil {
		return err
	}

	// 获取用户
	u, err := s.client.User.Get(ctx, userID)
	if err != nil {
		return err
	}

	// 验证旧密码
	if !verifyPassword(req.OldPassword, u.PasswordHash) {
		return ErrInvalidPassword
	}

	// 更新密码
	newPasswordHash, err := hashPassword(req.NewPassword)
	if err != nil {
		return err
	}
	return s.client.User.UpdateOneID(userID).
		SetPasswordHash(newPasswordHash).
		Exec(ctx)
}

// ResetPassword 管理员重置他人密码，不校验旧密码。
//
// 与 ChangePassword 的分工：
//   - ChangePassword：本人改自己的密码，必须提供旧密码；
//   - ResetPassword：管理员帮他人重置（员工忘密码、账号交接），凭管理员身份授权。
//
// callerRole 由鉴权层传入，不是客户端可控的请求字段。目标用户存在性先校验，
// 避免对不存在的 ID 返回成功（那会让前端误以为重置生效）。
func (s *UserService) ResetPassword(ctx context.Context, id, callerRole, newPassword string) error {
	if callerRole != "admin" {
		return ErrRoleTooHigh
	}
	if len(newPassword) < 6 {
		return &ServiceError{Code: 10001, Message: "新密码至少 6 位"}
	}

	userID, err := uuid.Parse(id)
	if err != nil {
		return &ServiceError{Code: 10001, Message: "无效的用户ID"}
	}

	exists, err := s.client.User.Query().Where(user.ID(userID)).Exist(ctx)
	if err != nil {
		return err
	}
	if !exists {
		return ErrUserNotFound
	}

	newHash, err := hashPassword(newPassword)
	if err != nil {
		return err
	}

	return s.client.User.UpdateOneID(userID).
		SetPasswordHash(newHash).
		Exec(ctx)
}

// DeleteUser 删除用户
func (s *UserService) DeleteUser(ctx context.Context, id string) error {
	userID, err := uuid.Parse(id)
	if err != nil {
		return err
	}

	return s.client.User.DeleteOneID(userID).Exec(ctx)
}

// ValidateLogin 验证登录
func (s *UserService) ValidateLogin(ctx context.Context, username, password string) (*ent.User, error) {
	u, err := s.GetUserByUsername(ctx, username)
	if err != nil {
		return nil, ErrUserNotFound
	}

	if !u.IsActive {
		return nil, ErrUserInactive
	}

	if !verifyPassword(password, u.PasswordHash) {
		return nil, ErrInvalidPassword
	}

	// 惰性迁移：存量账号还是 64 位 SHA-256 时，借这次「已知明文密码」的
	// 成功登录就地换成 bcrypt。放在登录成功之后，是为了让存量用户无感升级，
	// 不必全员重置密码；失败密码绝不能触发重写。
	if isLegacySHA256Hash(u.PasswordHash) {
		s.migrateLegacyPasswordHash(ctx, u, password)
	}

	return u, nil
}

// migrateLegacyPasswordHash 把登录成功的旧 SHA-256 哈希就地升级为 bcrypt。
//
// 更新条件里带上旧哈希值：并发登录、或管理员刚好重置了密码时，不会把
// 别人刚写入的新哈希覆盖回旧算法。
//
// 升级失败不影响本次登录 —— 密码刚刚已经验证通过，让正确密码因为一次
// 写库失败而无法登录是本末倒置；下次登录会重试迁移。
// 超过 72 字节的旧密码无法生成 bcrypt（GenerateFromPassword 会拒绝），
// 这类账号保持旧哈希继续可用，避免升级把存量用户锁死。
func (s *UserService) migrateLegacyPasswordHash(ctx context.Context, u *ent.User, password string) {
	newHash, err := hashPassword(password)
	if err != nil {
		return
	}

	_ = s.client.User.Update().
		Where(user.ID(u.ID), user.PasswordHashEQ(u.PasswordHash)).
		SetPasswordHash(newHash).
		Exec(ctx)
}

// toUserResponse 转换为响应格式
func (s *UserService) toUserResponse(u *ent.User) *UserResponse {
	resp := &UserResponse{
		ID:        u.ID.String(),
		Username:  u.Username,
		RealName:  u.FullName,
		Role:      string(u.Role),
		IsActive:  u.IsActive,
		CreatedAt: u.CreatedAt.Format("2006-01-02T15:04:05Z07:00"),
		UpdatedAt: u.UpdatedAt.Format("2006-01-02T15:04:05Z07:00"),
	}

	if u.Email != "" {
		resp.Email = u.Email
	}

	if u.Phone != "" {
		resp.Phone = u.Phone
	}

	return resp
}

// hashPassword 用 bcrypt 生成密码哈希。
//
// 取代原来的 SHA-256：SHA-256 是无盐快哈希，同一密码永远得到同一个值，
// 库一旦泄露可直接用彩虹表还原弱口令；bcrypt 带随机盐且可调工作因子，
// 暴力枚举成本高得多（SRS §8.2 NFR-011）。
func hashPassword(password string) (string, error) {
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		// 唯一可预期的是密码超过 bcrypt 的 72 字节上限。此时不能截断后
		// 继续建号：截断会让「前 72 字节相同的两个密码」互相能登录。
		return "", &ServiceError{Code: 10001, Message: "密码过长（bcrypt 最多支持 72 字节）"}
	}
	return string(hash), nil
}

// verifyPassword 校验密码，同时兼容存量 SHA-256 哈希。
//
// 按存储值的前缀分流而不是先尝试一遍旧算法：bcrypt 哈希不值得白算一次
// SHA-256，未知格式也必须拒绝而不是猜测。
func verifyPassword(password, storedHash string) bool {
	if strings.HasPrefix(storedHash, "$2") {
		return bcrypt.CompareHashAndPassword([]byte(storedHash), []byte(password)) == nil
	}
	return verifyLegacySHA256(password, storedHash)
}

// verifyLegacySHA256 校验升级前的 SHA-256 十六进制哈希。
//
// 仅用于存量数据登录过渡，新写入的哈希一律是 bcrypt。
func verifyLegacySHA256(password, storedHash string) bool {
	if !isLegacySHA256Hash(storedHash) {
		return false
	}
	sum := sha256.Sum256([]byte(password))
	want := hex.EncodeToString(sum[:])
	// 与旧实现逐字比较不同，这里用常量时间比较，避免按响应时间逐字节试探。
	// isLegacySHA256Hash 已保证长度为 64，ConstantTimeCompare 不会因长度不同短路。
	return subtle.ConstantTimeCompare([]byte(want), []byte(strings.ToLower(storedHash))) == 1
}

// isLegacySHA256Hash 判断是否为旧格式：64 位十六进制（SHA-256 的 32 字节）。
func isLegacySHA256Hash(hash string) bool {
	if len(hash) != sha256.Size*2 {
		return false
	}
	_, err := hex.DecodeString(hash)
	return err == nil
}

// 错误定义
var (
	ErrUserExists      = &ServiceError{Code: 40002, Message: "用户名已存在"}
	ErrUserNotFound    = &ServiceError{Code: 40001, Message: "用户不存在"}
	ErrUserInactive    = &ServiceError{Code: 20004, Message: "用户已禁用"}
	ErrInvalidPassword = &ServiceError{Code: 20001, Message: "密码错误"}

	// ErrRoleTooHigh 目标角色高于调用者，或角色值非法。
	//
	// 用 20004（CodeForbidden）而非 30001：这是权限拒绝，不是业务规则冲突。
	// 与 requireRole 中间件返回的 20004 保持一致，前端按 20004 做「无权限」
	// 提示时不会漏掉服务层这一条路径。
	ErrRoleTooHigh = &ServiceError{
		Code:    20004, // api.CodeForbidden
		Message: "无权创建或授予高于自身级别的角色",
	}
)

// ServiceError 服务错误
type ServiceError struct {
	Code    int
	Message string
}

func (e *ServiceError) Error() string {
	return e.Message
}
