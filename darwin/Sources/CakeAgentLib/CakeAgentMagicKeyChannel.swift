import Foundation
import GRPC
import NIOCore
import SwiftProtobuf

/// A channel that sends the VM's password (its magic key) with every call, whatever call options the call has.
final class CakeAgentMagicKeyChannel: GRPCChannel {
	private let channel: ClientConnection
	private let authorization: String

	init(channel: ClientConnection, magicKey: String) {
		self.channel = channel
		self.authorization = "Bearer \(magicKey)"
	}

	private func authorized(_ callOptions: CallOptions) -> CallOptions {
		var callOptions = callOptions

		callOptions.customMetadata.replaceOrAdd(name: "authorization", value: self.authorization)

		return callOptions
	}

	func makeCall<Request: SwiftProtobuf.Message, Response: SwiftProtobuf.Message>(path: String, type: GRPCCallType, callOptions: CallOptions, interceptors: [ClientInterceptor<Request, Response>]) -> Call<Request, Response> {
		return self.channel.makeCall(path: path, type: type, callOptions: self.authorized(callOptions), interceptors: interceptors)
	}

	func makeCall<Request: GRPCPayload, Response: GRPCPayload>(path: String, type: GRPCCallType, callOptions: CallOptions, interceptors: [ClientInterceptor<Request, Response>]) -> Call<Request, Response> {
		return self.channel.makeCall(path: path, type: type, callOptions: self.authorized(callOptions), interceptors: interceptors)
	}

	func close() -> EventLoopFuture<Void> {
		return self.channel.close()
	}

	func close(promise: EventLoopPromise<Void>) {
		self.channel.close(promise: promise)
	}

	func closeGracefully(deadline: NIODeadline, promise: EventLoopPromise<Void>) {
		self.channel.closeGracefully(deadline: deadline, promise: promise)
	}
}
