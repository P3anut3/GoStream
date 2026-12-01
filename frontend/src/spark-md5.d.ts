// spark-md5 没有自带类型。这里只声明用到的部分：按 ArrayBuffer 计算 MD5，可以一块一块地追加，
// 结果是 32 位小写十六进制。
declare module 'spark-md5' {
  interface IncrementalMD5 {
    append(data: ArrayBuffer): IncrementalMD5
    end(): string
  }
  const SparkMD5: {
    ArrayBuffer: {
      new (): IncrementalMD5
      hash(data: ArrayBuffer): string
    }
  }
  export default SparkMD5
}
